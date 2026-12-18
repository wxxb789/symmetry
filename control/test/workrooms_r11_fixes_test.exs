defmodule SymmetryControl.Workrooms.R11FixesTest do
  use SymmetryControl.DataCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Redaction
  alias SymmetryControl.Workrooms.Steering
  alias SymmetryControl.Workrooms.Switches

  setup do
    alice = user(%{"email" => "alice-r11@example.com"})
    bob = user(%{"email" => "bob-r11@example.com"})
    project = project()
    {inst_a, _} = instance(alice)
    {inst_b, _} = instance(bob)
    wt_a = worktree(inst_a)
    wt_b = worktree(inst_b)
    task_a = task(project, alice, %{host_instance_id: inst_a.id, worktree_id: wt_a})
    room_a = workroom(project, %{task_id: task_a, max_agent_hops: 3})

    %{
      alice: alice,
      bob: bob,
      project: project,
      inst_a: inst_a,
      inst_b: inst_b,
      wt_a: wt_a,
      wt_b: wt_b,
      task_a: task_a,
      room_a: room_a
    }
  end

  test "P1-08 expired/switch approval replay + payload conflict", ctx do
    r_app = run(ctx.inst_a, ctx.alice, ctx.room_a, %{task_id: ctx.task_a})
    claim(ctx.inst_a, ctx.wt_a, r_app)
    t_app = start_turn(r_app)
    app_id = Ecto.UUID.generate()

    assert {:ok, created_app} =
             Approvals.request(ctx.room_a, r_app.run_id, instance_credential(ctx.inst_a), %{
               claim_id: r_app.claim_id,
               generation: r_app.generation,
               runtime_epoch: 0,
               turn_id: t_app.turn_id,
               approval_id: app_id,
               payload: %{"tool" => "bash", "cmd" => "ls"}
             })

    assert created_app.state == "pending"

    {:ok, _sw} =
      Switches.initiate(ctx.task_a, user_credential(ctx.alice), %{
        from_run_id: r_app.run_id,
        to_agent_profile: "claude_code",
        expected_driver_revision: 1
      })

    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^r_app.run_id, :binary_id)),
      set: [expires_at: DateTime.shift(DateTime.utc_now(), minute: -5)]
    )

    Repo.update_all(
      from(r in "runs", where: r.id == type(^r_app.run_id, :binary_id)),
      set: [active_turn_id: nil, state: "succeeded"]
    )

    assert {:ok, replayed_expired} =
             Approvals.request(ctx.room_a, r_app.run_id, instance_credential(ctx.inst_a), %{
               claim_id: r_app.claim_id,
               generation: r_app.generation,
               runtime_epoch: 0,
               turn_id: t_app.turn_id,
               approval_id: app_id,
               payload: %{"tool" => "bash", "cmd" => "ls"}
             })

    assert replayed_expired.replayed == true
    assert replayed_expired.state == "expired"
    assert replayed_expired.decision == nil

    assert {:error, :idempotency_conflict} =
             Approvals.request(ctx.room_a, r_app.run_id, instance_credential(ctx.inst_a), %{
               claim_id: r_app.claim_id,
               generation: r_app.generation,
               runtime_epoch: 0,
               turn_id: t_app.turn_id,
               approval_id: app_id,
               payload: %{"tool" => "bash", "cmd" => "rm -rf /"}
             })
  end

  test "P1-06 irreversible dispatch_only boundary: quarantine before blocks dispatch, quarantine after rejects StartTurn",
       ctx do
    # Leg 1: Quarantine committed BEFORE dispatch_only blocks dispatch atomically.
    wt_q1 = worktree(ctx.inst_a)
    task_q1 = task(ctx.project, ctx.alice, %{host_instance_id: ctx.inst_a.id, worktree_id: wt_q1})
    room_q1 = workroom(ctx.project, %{task_id: task_q1, max_agent_hops: 3})

    {:ok, m_q1} =
      Messages.post_message(room_q1, user_credential(ctx.alice), %{
        body: "@codex secret-before-dispatch",
        client_msg_id: "r11-q1"
      })

    {:ok, adm_q1} = Admission.admit_next(room_q1, instance_credential(ctx.inst_a))

    q1_cred = %Credential{
      kind: :run_token,
      id: adm_q1["run_id"],
      instance_id: ctx.inst_a.id,
      user_id: ctx.alice.id,
      raw_token: adm_q1["run_token"]
    }

    {:ok, _} = Redaction.redact(room_q1, user_credential(ctx.alice), m_q1.seq, "secret", "r11-redact-before")

    assert {:error, :stale_redaction_version} =
             Steering.start_turn(adm_q1["run_id"], q1_cred, %{
               runtime_epoch: 0,
               turn_id: "turn-q1",
               steer_mode: "native_mid_turn",
               seed_room_seq: adm_q1["seed_room_seq"],
               seed_receipt: %{
                 "run_id" => adm_q1["run_id"],
                 "turn_id" => "turn-q1",
                 "seed_room_seq" => adm_q1["seed_room_seq"],
                 "seed_sha256" => adm_q1["seed_sha256"]
               },
               redaction_version: adm_q1["redaction_version"],
               dispatch_only: true,
               claim_id: adm_q1["claim_id"],
               generation: adm_q1["generation"]
             })

    # Leg 2: dispatch_only transitions request -> "dispatched" + records dispatched_redaction_version
    # and returns canonical_seed_json; a quarantine committed AFTER dispatch rejects StartTurn cleanly!
    wt_q2 = worktree(ctx.inst_a)
    task_q2 = task(ctx.project, ctx.alice, %{host_instance_id: ctx.inst_a.id, worktree_id: wt_q2})
    room_q2 = workroom(ctx.project, %{task_id: task_q2, max_agent_hops: 3})

    {:ok, m_q2} =
      Messages.post_message(room_q2, user_credential(ctx.alice), %{
        body: "@codex secret-after-dispatch",
        client_msg_id: "r11-q2"
      })

    {:ok, adm_q2} = Admission.admit_next(room_q2, instance_credential(ctx.inst_a))

    q2_cred = %Credential{
      kind: :run_token,
      id: adm_q2["run_id"],
      instance_id: ctx.inst_a.id,
      user_id: ctx.alice.id,
      raw_token: adm_q2["run_token"]
    }

    assert {:ok,
            %{
              authorized: true,
              observed_room_seq: 0,
              dispatched_redaction_version: 0,
              dispatched_at: dispatched_at,
              canonical_seed_json: canonical_seed_json,
              seed_sha256: dispatch_sha
            }} =
             Steering.start_turn(adm_q2["run_id"], q2_cred, %{
               runtime_epoch: 0,
               turn_id: "turn-q2",
               steer_mode: "native_mid_turn",
               seed_room_seq: adm_q2["seed_room_seq"],
               seed_receipt: %{
                 "run_id" => adm_q2["run_id"],
                 "turn_id" => "turn-q2",
                 "seed_room_seq" => adm_q2["seed_room_seq"],
                 "seed_sha256" => adm_q2["seed_sha256"]
               },
               redaction_version: adm_q2["redaction_version"],
               dispatch_only: true,
               claim_id: adm_q2["claim_id"],
               generation: adm_q2["generation"]
             })

    assert is_binary(dispatched_at) and dispatched_at != ""
    assert is_binary(canonical_seed_json) and dispatch_sha == adm_q2["seed_sha256"]

    # Verify durable state transition on execution_requests and runs!
    assert Repo.one(
             from(e in "execution_requests",
               where: e.id == type(^adm_q2["execution_request_id"], :binary_id),
               select: e.state
             )
           ) == "dispatched"

    assert %{
             dispatched_turn_id: "turn-q2",
             dispatched_redaction_version: 0
           } =
             Repo.one(
               from(r in "runs",
                 where: r.id == type(^adm_q2["run_id"], :binary_id),
                 select: %{
                   dispatched_turn_id: r.dispatched_turn_id,
                   dispatched_redaction_version: r.dispatched_redaction_version
                 }
               )
             )

    # Quarantine commits AFTER dispatch authorization -> StartTurn MUST fail closed!
    {:ok, _} = Redaction.redact(room_q2, user_credential(ctx.alice), m_q2.seq, "secret", "r11-redact-after")

    assert {:error, :stale_redaction_version} =
             Steering.start_turn(adm_q2["run_id"], q2_cred, %{
               runtime_epoch: 0,
               turn_id: "turn-q2",
               steer_mode: "native_mid_turn",
               seed_room_seq: adm_q2["seed_room_seq"],
               seed_receipt: %{
                 "run_id" => adm_q2["run_id"],
                 "turn_id" => "turn-q2",
                 "seed_room_seq" => adm_q2["seed_room_seq"],
                 "seed_sha256" => adm_q2["seed_sha256"]
               },
               redaction_version: adm_q2["redaction_version"],
               claim_id: adm_q2["claim_id"],
               generation: adm_q2["generation"]
             })

    # Leg 3 (P1-06): Final StartTurn without a committed dispatch marker MUST fail closed
    # (`:dispatch_required`), and a different turn_id MUST NOT activate or clear the first
    # turn's dispatch marker (`:turn_mismatch`)!
    wt_q3 = worktree(ctx.inst_a)
    task_q3 = task(ctx.project, ctx.alice, %{host_instance_id: ctx.inst_a.id, worktree_id: wt_q3})
    room_q3 = workroom(ctx.project, %{task_id: task_q3, max_agent_hops: 3})

    {:ok, _} =
      Messages.post_message(room_q3, user_credential(ctx.alice), %{
        body: "@codex verify turn dispatch binding",
        client_msg_id: "r12-q3"
      })

    {:ok, adm_q3} = Admission.admit_next(room_q3, instance_credential(ctx.inst_a))

    q3_cred = %Credential{
      kind: :run_token,
      id: adm_q3["run_id"],
      instance_id: ctx.inst_a.id,
      user_id: ctx.alice.id,
      raw_token: adm_q3["run_token"]
    }

    # Final StartTurn with NO prior dispatch_only commit -> :dispatch_required
    assert {:error, :dispatch_required} =
             Steering.start_turn(adm_q3["run_id"], q3_cred, %{
               runtime_epoch: 0,
               turn_id: "turn-q3-first",
               steer_mode: "unsupported",
               seed_room_seq: adm_q3["seed_room_seq"],
               seed_receipt: %{
                 "run_id" => adm_q3["run_id"],
                 "turn_id" => "turn-q3-first",
                 "seed_room_seq" => adm_q3["seed_room_seq"],
                 "seed_sha256" => adm_q3["seed_sha256"]
               },
               redaction_version: adm_q3["redaction_version"],
               claim_id: adm_q3["claim_id"],
               generation: adm_q3["generation"]
             })

    # Commit dispatch_only for turn-q3-first
    assert {:ok, %{authorized: true, turn_id: "turn-q3-first"}} =
             Steering.start_turn(adm_q3["run_id"], q3_cred, %{
               runtime_epoch: 0,
               turn_id: "turn-q3-first",
               steer_mode: "unsupported",
               seed_room_seq: adm_q3["seed_room_seq"],
               seed_receipt: %{
                 "run_id" => adm_q3["run_id"],
                 "turn_id" => "turn-q3-first",
                 "seed_room_seq" => adm_q3["seed_room_seq"],
                 "seed_sha256" => adm_q3["seed_sha256"]
               },
               redaction_version: adm_q3["redaction_version"],
               dispatch_only: true,
               claim_id: adm_q3["claim_id"],
               generation: adm_q3["generation"]
             })

    # A different turn_id on the same run/version MUST NOT activate or clear turn-q3-first's dispatch marker!
    assert {:error, :turn_mismatch} =
             Steering.start_turn(adm_q3["run_id"], q3_cred, %{
               runtime_epoch: 0,
               turn_id: "turn-q3-impostor",
               steer_mode: "unsupported",
               seed_room_seq: adm_q3["seed_room_seq"],
               seed_receipt: %{
                 "run_id" => adm_q3["run_id"],
                 "turn_id" => "turn-q3-impostor",
                 "seed_room_seq" => adm_q3["seed_room_seq"],
                 "seed_sha256" => adm_q3["seed_sha256"]
               },
               redaction_version: adm_q3["redaction_version"],
               claim_id: adm_q3["claim_id"],
               generation: adm_q3["generation"]
             })

    # First turn's dispatch marker MUST remain intact and final StartTurn for turn-q3-first succeeds!
    assert Repo.one(
             from(r in "runs",
               where: r.id == type(^adm_q3["run_id"], :binary_id),
               select: r.dispatched_turn_id
             )
           ) == "turn-q3-first"

    assert {:ok, %{replayed: false, turn_id: "turn-q3-first"}} =
             Steering.start_turn(adm_q3["run_id"], q3_cred, %{
               runtime_epoch: 0,
               turn_id: "turn-q3-first",
               steer_mode: "unsupported",
               seed_room_seq: adm_q3["seed_room_seq"],
               seed_receipt: %{
                 "run_id" => adm_q3["run_id"],
                 "turn_id" => "turn-q3-first",
                 "seed_room_seq" => adm_q3["seed_room_seq"],
                 "seed_sha256" => adm_q3["seed_sha256"]
               },
               redaction_version: adm_q3["redaction_version"],
               claim_id: adm_q3["claim_id"],
               generation: adm_q3["generation"]
             })

    # Idempotent replay of the already-active turn succeeds without a fresh dispatch marker.
    assert {:ok, %{replayed: true, turn_id: "turn-q3-first"}} =
             Steering.start_turn(adm_q3["run_id"], q3_cred, %{
               runtime_epoch: 0,
               turn_id: "turn-q3-first",
               steer_mode: "unsupported",
               seed_room_seq: adm_q3["seed_room_seq"],
               seed_receipt: %{
                 "run_id" => adm_q3["run_id"],
                 "turn_id" => "turn-q3-first",
                 "seed_room_seq" => adm_q3["seed_room_seq"],
                 "seed_sha256" => adm_q3["seed_sha256"]
               },
               redaction_version: adm_q3["redaction_version"],
               claim_id: adm_q3["claim_id"],
               generation: adm_q3["generation"]
             })

    # Settle turn-q3-first -> run stays `running` with `active_turn_id == nil`.
    # Attempting a SECOND turn on the running run WITHOUT `dispatch_only` MUST reject `:dispatch_required`!
    {:ok, _settled} =
      Messages.publish_reply(room_q3, adm_q3["run_id"], q3_cred, %{
        runtime_epoch: 0,
        turn_id: "turn-q3-first",
        body: "first turn done",
        claim_id: adm_q3["claim_id"],
        generation: adm_q3["generation"]
      })

    assert {:error, :dispatch_required} =
             Steering.start_turn(adm_q3["run_id"], q3_cred, %{
               runtime_epoch: 0,
               turn_id: "turn-q3-second-no-dispatch",
               steer_mode: "unsupported",
               redaction_version: adm_q3["redaction_version"],
               claim_id: adm_q3["claim_id"],
               generation: adm_q3["generation"]
             })

    # Committing `dispatch_only` for the second turn then permits activation cleanly.
    assert {:ok, %{authorized: true, turn_id: "turn-q3-second"}} =
             Steering.start_turn(adm_q3["run_id"], q3_cred, %{
               runtime_epoch: 0,
               turn_id: "turn-q3-second",
               steer_mode: "unsupported",
               redaction_version: adm_q3["redaction_version"],
               dispatch_only: true,
               claim_id: adm_q3["claim_id"],
               generation: adm_q3["generation"]
             })

    assert {:ok, %{replayed: false, turn_id: "turn-q3-second"}} =
             Steering.start_turn(adm_q3["run_id"], q3_cred, %{
               runtime_epoch: 0,
               turn_id: "turn-q3-second",
               steer_mode: "unsupported",
               redaction_version: adm_q3["redaction_version"],
               claim_id: adm_q3["claim_id"],
               generation: adm_q3["generation"]
             })
  end

  test "P2-05 & P1-R10-01: silent NO_REPLY, held_draft, and invalid session IDs", ctx do
    # 1. Silent NO_REPLY persists observed_native_session_id on runs for record_switch_resumed.
    {sw_s, adm_s, s_cred, room_s} = setup_switch_wake(ctx, "silent-claude-77")

    {:ok, _} =
      Steering.start_turn(adm_s["run_id"], s_cred, %{
        runtime_epoch: 0,
        turn_id: "turn-silent-b",
        steer_mode: "unsupported",
        seed_room_seq: adm_s["seed_room_seq"],
        redaction_version: adm_s["redaction_version"],
        dispatch_only: true,
        seed_receipt: %{
          "run_id" => adm_s["run_id"],
          "turn_id" => "turn-silent-b",
          "seed_room_seq" => adm_s["seed_room_seq"],
          "seed_sha256" => adm_s["seed_sha256"]
        },
        claim_id: adm_s["claim_id"],
        generation: adm_s["generation"]
      })

    {:ok, _} =
      Steering.start_turn(adm_s["run_id"], s_cred, %{
        runtime_epoch: 0,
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

    {:ok, silent_ack} =
      Messages.publish_reply(room_s, adm_s["run_id"], s_cred, %{
        runtime_epoch: 0,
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
             Switches.record_resumed(sw_s.switch_id, instance_credential(ctx.inst_b), %{
               run_id: adm_s["run_id"],
               turn_id: "turn-silent-b",
               native_session_id: "silent-claude-77",
               resumed: true
             })

    # 2. Held draft ALSO persists observed_native_session_id on runs so record_switch_resumed succeeds!
    {sw_h, adm_h, h_cred, room_h} = setup_switch_wake(ctx, "held-claude-88")

    {:ok, _} =
      Steering.start_turn(adm_h["run_id"], h_cred, %{
        runtime_epoch: 0,
        turn_id: "turn-held-b",
        steer_mode: "unsupported",
        seed_room_seq: adm_h["seed_room_seq"],
        redaction_version: adm_h["redaction_version"],
        dispatch_only: true,
        seed_receipt: %{
          "run_id" => adm_h["run_id"],
          "turn_id" => "turn-held-b",
          "seed_room_seq" => adm_h["seed_room_seq"],
          "seed_sha256" => adm_h["seed_sha256"]
        },
        claim_id: adm_h["claim_id"],
        generation: adm_h["generation"]
      })

    {:ok, _} =
      Steering.start_turn(adm_h["run_id"], h_cred, %{
        runtime_epoch: 0,
        turn_id: "turn-held-b",
        steer_mode: "unsupported",
        seed_room_seq: adm_h["seed_room_seq"],
        redaction_version: adm_h["redaction_version"],
        seed_receipt: %{
          "run_id" => adm_h["run_id"],
          "turn_id" => "turn-held-b",
          "seed_room_seq" => adm_h["seed_room_seq"],
          "seed_sha256" => adm_h["seed_sha256"]
        },
        claim_id: adm_h["claim_id"],
        generation: adm_h["generation"]
      })

    # Advance room_seq so turn-held-b is stale and must settle via hold_stale_reply.
    {:ok, _} = Messages.post_message(room_h, user_credential(ctx.bob), %{body: "newer", client_msg_id: "r11-held-bump"})

    assert {:ok, held_res} =
             Messages.hold_stale_reply(room_h, adm_h["run_id"], h_cred, %{
               runtime_epoch: 0,
               turn_id: "turn-held-b",
               body: "stale draft reply",
               claim_id: adm_h["claim_id"],
               generation: adm_h["generation"],
               observed_native_session_id: "held-claude-88"
             })

    assert held_res.state == "reconciling"

    assert {:ok, %{"resumed" => true}} =
             Switches.record_resumed(sw_h.switch_id, instance_credential(ctx.inst_b), %{
               run_id: adm_h["run_id"],
               turn_id: "turn-held-b",
               native_session_id: "held-claude-88",
               resumed: true
             })

    # 3. Invalid / whitespace / secret-like observed_native_session_id is dropped on publish_reply & hold_stale_reply!
    {sw_bad, adm_bad, bad_cred, room_bad} = setup_switch_wake(ctx, "valid-claude-99")

    {:ok, _} =
      Steering.start_turn(adm_bad["run_id"], bad_cred, %{
        runtime_epoch: 0,
        turn_id: "turn-bad-sess",
        steer_mode: "unsupported",
        seed_room_seq: adm_bad["seed_room_seq"],
        redaction_version: adm_bad["redaction_version"],
        dispatch_only: true,
        seed_receipt: %{
          "run_id" => adm_bad["run_id"],
          "turn_id" => "turn-bad-sess",
          "seed_room_seq" => adm_bad["seed_room_seq"],
          "seed_sha256" => adm_bad["seed_sha256"]
        },
        claim_id: adm_bad["claim_id"],
        generation: adm_bad["generation"]
      })

    {:ok, _} =
      Steering.start_turn(adm_bad["run_id"], bad_cred, %{
        runtime_epoch: 0,
        turn_id: "turn-bad-sess",
        steer_mode: "unsupported",
        seed_room_seq: adm_bad["seed_room_seq"],
        redaction_version: adm_bad["redaction_version"],
        seed_receipt: %{
          "run_id" => adm_bad["run_id"],
          "turn_id" => "turn-bad-sess",
          "seed_room_seq" => adm_bad["seed_room_seq"],
          "seed_sha256" => adm_bad["seed_sha256"]
        },
        claim_id: adm_bad["claim_id"],
        generation: adm_bad["generation"]
      })

    {:ok, pub_bad} =
      Messages.publish_reply(room_bad, adm_bad["run_id"], bad_cred, %{
        runtime_epoch: 0,
        turn_id: "turn-bad-sess",
        body: "normal reply",
        claim_id: adm_bad["claim_id"],
        generation: adm_bad["generation"],
        observed_native_session_id: "invalid prose Bearer ghp_secret"
      })

    refute Map.has_key?(pub_bad.event["payload"], "observed_native_session_id")

    assert Repo.one(
             from(r in "runs",
               where: r.id == type(^adm_bad["run_id"], :binary_id),
               select: r.observed_native_session_id
             )
           ) == nil

    assert {:error, :invalid_fidelity} =
             Switches.record_resumed(sw_bad.switch_id, instance_credential(ctx.inst_b), %{
               run_id: adm_bad["run_id"],
               turn_id: "turn-bad-sess",
               native_session_id: "valid-claude-99",
               resumed: true
             })
  end

  test "R14-01: failed/unobserved writer explicit NO_REPLY with Git mutations preserves visible failure and mutation receipt",
       ctx do
    writer_run =
      run(ctx.inst_a, ctx.alice, ctx.room_a, %{task_id: ctx.task_a, target_agent_profile: "codex", access_mode: "writer"})

    claim(ctx.inst_a, ctx.wt_a, writer_run)
    t_mut = start_turn(writer_run, %{turn_id: "turn-r14-fail-mut"})

    head = String.duplicate("a", 40)
    before_sha = String.duplicate("1", 64)
    after_sha = String.duplicate("2", 64)

    assert {:ok, receipt} =
             Messages.publish_reply(ctx.room_a, writer_run.run_id, run_credential(writer_run), %{
               claim_id: writer_run.claim_id,
               generation: writer_run.generation,
               runtime_epoch: 0,
               turn_id: t_mut.turn_id,
               body: "Turn process exited with error: exit status 1",
               silence_intent: true,
               before_head: head,
               after_head: head,
               before_status_sha256: before_sha,
               after_status_sha256: after_sha,
               before_content_sha256: before_sha,
               after_content_sha256: after_sha,
               mutated_files: 1,
               mutation_evidence_status: "unknown"
             })

    refute receipt.silent
    assert receipt.event["kind"] == "system_notice"
    assert receipt.event["payload"]["notice"] == "writer_no_reply_mutation_receipt"
    assert receipt.event["payload"]["mutated_files"] == 1
    assert receipt.event["payload"]["evidence_verified"] == true
    assert receipt.event["payload"]["failure_outcome"] == "Turn process exited with error: exit status 1"
    assert receipt.event["payload"]["body"] =~ "codex modified 1 file without prose comment"
    assert receipt.event["payload"]["body"] =~ "Turn process exited with error: exit status 1"

    # Unchanged failed writer with silence_intent MUST NOT settle silently and persists visible failure.
    Repo.update_all(
      from(r in "runs", where: r.id == type(^writer_run.run_id, :binary_id)),
      set: [observed_room_seq: receipt.room_seq]
    )

    t_clean_fail = start_turn(writer_run, %{turn_id: "turn-r14-fail-clean"})

    assert {:ok, clean_fail} =
             Messages.publish_reply(ctx.room_a, writer_run.run_id, run_credential(writer_run), %{
               claim_id: writer_run.claim_id,
               generation: writer_run.generation,
               runtime_epoch: 0,
               turn_id: t_clean_fail.turn_id,
               body: "Turn process exited with error: exit status 1",
               silence_intent: true,
               before_head: head,
               after_head: head,
               before_status_sha256: before_sha,
               after_status_sha256: before_sha,
               before_content_sha256: before_sha,
               after_content_sha256: before_sha,
               mutated_files: 0,
               mutation_evidence_status: "unknown"
             })

    refute clean_fail.silent
    assert clean_fail.event["kind"] == "message"
    assert clean_fail.event["payload"]["body"] == "Turn process exited with error: exit status 1"

    # Failed readonly turn with silence_intent MUST NEVER settle silently!
    ro_run =
      run(ctx.inst_a, ctx.alice, ctx.room_a, %{
        task_id: ctx.task_a,
        target_agent_profile: "consultant",
        access_mode: "readonly"
      })

    Repo.update_all(
      from(r in "runs", where: r.id == type(^ro_run.run_id, :binary_id)),
      set: [observed_room_seq: clean_fail.room_seq]
    )

    t_ro_fail = start_turn(ro_run, %{turn_id: "turn-r14-ro-fail"})

    assert {:ok, ro_fail} =
             Messages.publish_reply(ctx.room_a, ro_run.run_id, run_credential(ro_run), %{
               claim_id: ro_run.claim_id,
               generation: ro_run.generation,
               runtime_epoch: 0,
               turn_id: t_ro_fail.turn_id,
               body: "Turn process exited with error: exit status 1",
               silence_intent: true,
               mutation_evidence_status: "unknown"
             })

    refute ro_fail.silent
    assert ro_fail.event["kind"] == "message"
    assert ro_fail.event["payload"]["body"] == "Turn process exited with error: exit status 1"
  end

  defp setup_switch_wake(ctx, seeded_session) do
    wt = worktree(ctx.inst_b)
    t = task(ctx.project, ctx.bob, %{host_instance_id: ctx.inst_b.id, worktree_id: wt})
    rm = workroom(ctx.project, %{task_id: t, max_agent_hops: 3})
    r1 = run(ctx.inst_b, ctx.bob, rm, %{task_id: t})
    claim(ctx.inst_b, wt, r1)

    {:ok, sw} =
      Switches.initiate(t, user_credential(ctx.bob), %{
        from_run_id: r1.run_id,
        to_agent_profile: "claude_code",
        expected_driver_revision: 1
      })

    stop_receipt = %{
      "schema_version" => "symmetry.v2.switch_receipt",
      "switch_id" => sw.switch_id,
      "worktree_id" => wt,
      "from_run_id" => r1.run_id,
      "outcome" => "completed",
      "stop_proof" => %{
        "wait_stopped" => true,
        "os_mechanism" => "windows_job_object",
        "claim_id" => r1.claim_id,
        "generation" => 1,
        "runtime_epoch" => 0,
        "owner_session_id" => "session-" <> r1.run_id,
        "launch_id" => "launch-" <> r1.run_id,
        "receipt_id" => "rcpt-" <> r1.run_id
      },
      "fidelity" => %{
        "converted" => true,
        "installed" => true,
        "loaded" => true,
        "resumed" => nil,
        "seeded_target_session_id" => seeded_session,
        "losses" => %{
          "encrypted_thinking_stripped" => 0,
          "role_flattened" => 0,
          "aborted_partial_tool" => 0,
          "truncated_tool_output" => 0,
          "fallback_constructed_context" => 0
        }
      }
    }

    {:ok, _} = SymmetryControl.Runs.record_stop_proof(sw.switch_id, stop_receipt, instance_credential(ctx.inst_b))
    {:ok, comp} = Switches.complete(sw.switch_id, instance_credential(ctx.inst_b), stop_receipt)
    {:ok, adm} = Admission.admit_next(rm, instance_credential(ctx.inst_b), %{request_id: comp["wake_request_id"]})

    cred = %Credential{
      kind: :run_token,
      id: adm["run_id"],
      instance_id: ctx.inst_b.id,
      user_id: ctx.bob.id,
      raw_token: adm["run_token"]
    }

    {sw, adm, cred, rm}
  end
end
