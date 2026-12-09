defmodule SymmetryControl.Workrooms.Round2FixesTest do
  use SymmetryControl.DataCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms
  alias SymmetryControl.Workrooms.ChunkTracker

  setup do
    alice = user(%{"email" => "r2-alice@example.com"})
    bob = user(%{"email" => "r2-bob@example.com"})
    project = project()
    {inst_a, inst_a_token} = instance(alice)
    {inst_b, _inst_b_token} = instance(bob)
    wt_a = worktree(inst_a)
    wt_b = worktree(inst_b)
    task_a = task(project, alice, %{host_instance_id: inst_a.id, worktree_id: wt_a})
    room_a = workroom(project, %{task_id: task_a, max_agent_hops: 3})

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
      room_a: room_a
    }
  end

  test "P1-03: admission records seed_room_seq and start_turn never blindly stamps newer room_seq; steer binds intended turn",
       ctx do
    {:ok, msg1} =
      Workrooms.post_message(ctx.room_a, user_credential(ctx.alice), %{
        body: "@codex work on task",
        client_msg_id: "p103-1"
      })

    # Admit at room_seq == 1 -> run.seed_room_seq == 1.
    {:ok, admitted} = Workrooms.admit_next(ctx.room_a, instance_credential(ctx.inst_a))
    assert admitted["seed_room_seq"] == msg1.seq

    run_cred = %Credential{
      kind: :run_token,
      id: admitted["run_id"],
      instance_id: ctx.inst_a.id,
      user_id: ctx.alice.id,
      raw_token: admitted["run_token"]
    }

    {:ok, _} =
      Workrooms.acquire_claim(ctx.wt_a, instance_credential(ctx.inst_a), %{
        run_id: admitted["run_id"],
        claim_id: admitted["claim_id"],
        generation: admitted["generation"]
      })

    # New message arrives BEFORE start_turn (room_seq advances to 2).
    {:ok, msg2} =
      Workrooms.post_message(ctx.room_a, user_credential(ctx.alice), %{
        body: "[discuss] extra context after admission",
        client_msg_id: "p103-2"
      })

    assert msg2.seq == 2

    # start_turn MUST NOT blindly stamp room.room_seq (2); it stays bounded at seed_room_seq (1)!
    {:ok, started} =
      Workrooms.start_turn(admitted["run_id"], run_cred, %{
        turn_id: "turn-a",
        steer_mode: "native_mid_turn",
        claim_id: admitted["claim_id"],
        generation: admitted["generation"]
      })

    assert started.observed_room_seq == 1

    # Publishing now MUST fail stale_room_seq:2 instead of pretending to have observed msg2!
    assert {:error, {:stale_room_seq, 2}} =
             Workrooms.publish_reply(ctx.room_a, admitted["run_id"], run_cred, %{
               turn_id: "turn-a",
               body: "blind reply",
               claim_id: admitted["claim_id"],
               generation: admitted["generation"]
             })

    # Steer dispatched while turn-a is active stores target_turn_id == "turn-a";
    # a later turn cannot ack it.
    {:ok, _msg3} =
      Workrooms.post_message(ctx.room_a, user_credential(ctx.alice), %{
        body: "@codex adjust",
        client_msg_id: "p103-3"
      })

    cmd =
      Repo.one!(
        from(c in "run_commands",
          where: c.run_id == type(^admitted["run_id"], :binary_id),
          select: %{id: c.id, target_turn_id: c.target_turn_id, covered_room_seq: c.covered_room_seq}
        )
      )

    assert cmd.target_turn_id == "turn-a"

    assert {:error, :turn_mismatch} =
             Workrooms.ack_steer_applied(admitted["run_id"], Ecto.UUID.load!(cmd.id), run_cred, %{
               turn_id: "turn-other",
               covered_room_seq: cmd.covered_room_seq,
               claim_id: admitted["claim_id"],
               generation: admitted["generation"]
             })
  end

  test "P1-04 & P1-06: HoldStaleReply requires active turn & live lease, reconciliation loads redacted events, and quarantine scrubs settled commands & seed_payload",
       ctx do
    r = run(ctx.inst_a, ctx.alice, ctx.room_a, %{task_id: ctx.task_a})
    claim(ctx.inst_a, ctx.wt_a, r)
    turn = start_turn(r)

    {:ok, msg} =
      Workrooms.post_message(ctx.room_a, user_credential(ctx.alice), %{
        body: "@codex SUPER_SECRET_TOKEN_999",
        client_msg_id: "p104-1"
      })

    # Arbitrary turn_id MUST be rejected (cannot clear real active turn).
    assert {:error, :turn_not_active} =
             Workrooms.hold_stale_reply(ctx.room_a, r.run_id, run_credential(r), %{
               turn_id: "fake-turn-id",
               body: "stale"
             })

    # Expired lease MUST be rejected by authorize_fence!
    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^r.run_id, :binary_id)),
      set: [expires_at: DateTime.shift(DateTime.utc_now(), minute: -5)]
    )

    assert {:error, :lease_expired} =
             Workrooms.hold_stale_reply(ctx.room_a, r.run_id, run_credential(r), %{
               turn_id: turn.turn_id,
               body: "stale"
             })

    # Restore live lease, settle steer command to applied first, then hold stale reply.
    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^r.run_id, :binary_id)),
      set: [expires_at: DateTime.shift(DateTime.utc_now(), minute: 10)]
    )

    cmd_id =
      Repo.one!(from(c in "run_commands", where: c.run_id == type(^r.run_id, :binary_id), select: c.id))

    Repo.update_all(from(c in "run_commands", where: c.id == ^cmd_id), set: [state: "applied"])

    {:ok, held} =
      Workrooms.hold_stale_reply(ctx.room_a, r.run_id, run_credential(r), %{
        turn_id: turn.turn_id,
        body: "draft before secret"
      })

    assert held.reconcile_request_id

    # Redact msg (seq 1) -> MUST scrub settled run_commands AND execution_requests.seed_payload!
    {:ok, _} = Workrooms.redact(ctx.room_a, user_credential(ctx.alice), msg.seq, "leaked secret", "redact-cmd-1")

    assert Repo.one!(from(c in "run_commands", where: c.id == ^cmd_id, select: c.payload)) == %{
             "redacted" => true,
             "target_seq" => msg.seq
           }

    assert Repo.one!(
             from(e in "execution_requests",
               where: e.id == type(^held.reconcile_request_id, :binary_id),
               select: e.seed_payload
             )
           ) == %{"redacted" => true, "target_seq" => msg.seq}

    # Admitting a fresh reconcile request loads redacted tombstones instead of raw quarantined text.
    {:ok, admitted} =
      Workrooms.admit_next(ctx.room_a, instance_credential(ctx.inst_a), %{request_id: held.reconcile_request_id})

    assert admitted["seed_payload"]["redaction_version"] == 1
  end

  test "P1-08 & P1-11: proactive approval expiry emits Workroom event; writer NO_REPLY requires verified clean before/after evidence",
       ctx do
    r = run(ctx.inst_a, ctx.alice, ctx.room_a, %{task_id: ctx.task_a, access_mode: "writer"})
    claim(ctx.inst_a, ctx.wt_a, r)
    turn = start_turn(r)

    {:ok, approval} =
      Workrooms.request_approval(ctx.room_a, r.run_id, instance_credential(ctx.inst_a), %{
        turn_id: turn.turn_id,
        payload: %{"tool" => "bash"}
      })

    # Expire lease and run proactive expiry -> emits durable approval_state expired event.
    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^r.run_id, :binary_id)),
      set: [expires_at: DateTime.shift(DateTime.utc_now(), minute: -1)]
    )

    {:ok, expired_events} = Workrooms.expire_stale_approvals(ctx.room_a)
    assert length(expired_events) == 1
    assert hd(expired_events)["kind"] == "approval_state"
    assert hd(expired_events)["payload"]["status"] == "expired"
    assert hd(expired_events)["payload"]["approval_request_id"] == approval.approval_id

    # Restore lease and test P1-11 writer NO_REPLY with omitted evidence vs verified clean evidence.
    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^r.run_id, :binary_id)),
      set: [expires_at: DateTime.shift(DateTime.utc_now(), minute: 10)]
    )

    # Refresh run turn watermark to current room_seq.
    Repo.update_all(
      from(x in "runs", where: x.id == type(^r.run_id, :binary_id)),
      set: [observed_room_seq: hd(expired_events)["seq"]]
    )

    # Omitting before/after evidence MUST NOT silently settle a writer NO_REPLY!
    {:ok, unverified} =
      Workrooms.publish_reply(ctx.room_a, r.run_id, run_credential(r), %{
        turn_id: turn.turn_id,
        body: "NO_REPLY"
      })

    refute unverified.silent
    assert unverified.event["kind"] == "system_notice"
    assert unverified.event["payload"]["evidence_verified"] == false

    # Start next turn and provide daemon-verified clean before/after evidence -> settles silently!
    turn2 = start_turn(r, %{turn_id: "clean-writer-turn"})

    {:ok, clean} =
      Workrooms.publish_reply(ctx.room_a, r.run_id, run_credential(r), %{
        turn_id: turn2.turn_id,
        body: "NO_REPLY",
        before_head: String.duplicate("a", 40),
        after_head: String.duplicate("a", 40),
        before_status_sha256: String.duplicate("b", 64),
        after_status_sha256: String.duplicate("b", 64),
        mutating_tools: []
      })

    assert clean.silent == true
    assert clean.event == nil
  end

  test "New P1 snapshot_relay: rejects live writer on source, unowned destination worktree, and expired consent", ctx do
    oid = String.duplicate("a", 40)
    sha = String.duplicate("b", 64)

    {:ok, staged} =
      Workrooms.stage_relay_candidate(ctx.task_a, instance_credential(ctx.inst_a), %{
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

    # Destination worktree owned by Instance A (NOT Instance B) MUST fail closed!
    assert {:error, :worktree_not_found} =
             Workrooms.complete_relay_transfer(staged["transfer_id"], instance_credential(ctx.inst_b), %{
               verified_candidate_oid: oid,
               target_worktree_id: ctx.wt_a
             })

    # If a writer acquires source claim AFTER consent, completion MUST NOT clear the live writer!
    live_run = run(ctx.inst_a, ctx.alice, ctx.room_a, %{task_id: ctx.task_a})
    claim(ctx.inst_a, ctx.wt_a, live_run)

    assert {:error, :worktree_claimed} =
             Workrooms.complete_relay_transfer(staged["transfer_id"], instance_credential(ctx.inst_b), %{
               verified_candidate_oid: oid,
               target_worktree_id: ctx.wt_b
             })

    assert Workrooms.fetch_claim(ctx.inst_a.id, ctx.wt_a).owner_run_id == live_run.run_id
  end

  test "P2-03, P2-07 & P2-09: ChunkTracker survives channel disconnect & enforces producer incarnation; idempotency digests include readonly_targets; inbox & artifact pinning work E2E",
       ctx do
    # ChunkTracker lives outside any channel process and binds producer_id.
    key = {ctx.room_a, Ecto.UUID.generate(), "turn-chunk-1"}
    assert :ok = ChunkTracker.advance(key, "prod-A", 1)
    assert {:error, :producer_mismatch} = ChunkTracker.advance(key, "prod-B", 2)
    assert :ok = ChunkTracker.advance(key, "prod-A", 2)
    assert :ok = ChunkTracker.clear(key)

    # P2-07: post_message digest includes readonly_targets.
    {:ok, first} =
      Workrooms.post_message(ctx.room_a, user_credential(ctx.alice), %{
        body: "@codex review",
        client_msg_id: "ro-digest-1",
        readonly_targets: ["codex"]
      })

    assert {:error, :idempotency_conflict} =
             Workrooms.post_message(ctx.room_a, user_credential(ctx.alice), %{
               body: "@codex review",
               client_msg_id: "ro-digest-1",
               readonly_targets: []
             })

    # P2-09: follower inbox delivery + artifact pinning write owner.
    {:ok, thread} = Workrooms.open_thread(ctx.room_a, user_credential(ctx.alice), %{root_event_seq: first.seq})
    {:ok, _} = Workrooms.subscribe_thread(ctx.room_a, thread["thread_id"], user_credential(ctx.bob))

    {:ok, _} =
      Workrooms.post_message(ctx.room_a, user_credential(ctx.alice), %{
        body: "inbox delivery check",
        client_msg_id: "inbox-1",
        thread_id: thread["thread_id"]
      })

    {:ok, inbox} = Workrooms.list_inbox(user_credential(ctx.bob))
    assert length(inbox) == 1
    assert hd(inbox)["workroom_id"] == ctx.room_a

    {:ok, pinned} =
      Workrooms.pin_artifact(ctx.task_a, user_credential(ctx.alice), %{
        artifact_key: "r2-evidence",
        title: "Round 2 Verification Report",
        kind: "report",
        uri: "docs/r2.md"
      })

    assert pinned["artifact_key"] == "r2-evidence"

    {:ok, snap} = Workrooms.join_payload(ctx.room_a, user_credential(ctx.alice), 0, 0)
    assert Enum.any?(snap["snapshot"]["artifacts"], &(&1["artifact_key"] == "r2-evidence"))
  end

  test "New P2: concurrent overlapping admission, driver takeover, and approval resolution never deadlock", ctx do
    {:ok, _} =
      Workrooms.post_message(ctx.room_a, user_credential(ctx.alice), %{
        body: "@codex concurrent test",
        client_msg_id: "conc-1"
      })

    r = run(ctx.inst_a, ctx.alice, ctx.room_a, %{task_id: ctx.task_a})
    claim(ctx.inst_a, ctx.wt_a, r)
    turn = start_turn(r)

    {:ok, approval} =
      Workrooms.request_approval(ctx.room_a, r.run_id, instance_credential(ctx.inst_a), %{
        turn_id: turn.turn_id,
        payload: %{"tool" => "edit"}
      })

    # Launch overlapping concurrent transactions on the same (task, room, run, approval) domain.
    tasks = [
      Task.async(fn ->
        Workrooms.admit_next(ctx.room_a, instance_credential(ctx.inst_a))
      end),
      Task.async(fn ->
        Workrooms.take_driver(ctx.task_a, user_credential(ctx.bob), %{
          expected_driver_user_id: ctx.alice.id,
          expected_driver_revision: 1,
          client_command_id: "conc-driver"
        })
      end),
      Task.async(fn ->
        Workrooms.resolve_approval(ctx.room_a, approval.approval_id, user_credential(ctx.alice), "approved", "conc-app")
      end)
    ]

    results = Task.await_many(tasks, 10_000)
    # Every transaction completes cleanly (either :ok or domain conflict) with zero PG deadlocks!
    assert length(results) == 3
    Enum.each(results, fn res -> assert match?({:ok, _}, res) or match?({:error, _}, res) end)
  end
end
