defmodule SymmetryControl.Gdd.IntentsTest do
  use SymmetryControl.DataCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Accounts
  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Gdd
  alias SymmetryControl.Gdd.Intents
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs

  @subject "0123456789abcdef0123456789abcdef01234567"
  @other_subject "fedcba9876543210fedcba9876543210fedcba98"
  @policy :binary.copy(<<7>>, 32)

  setup do
    alice = user(%{"email" => "alice@example.com"})
    project = project()
    {instance, _token} = instance(alice)
    bundle_id = bundle_revision()

    task =
      task(project, alice, %{
        execution_mode: "gdd",
        mode_generation: 1,
        title: "GDD intent task",
        host_instance_id: instance.id
      })

    Repo.update_all(
      from(t in "tasks", where: t.id == type(^task, :binary_id)),
      set: [check_policy_sha256: @policy, active_bundle_revision_id: Ecto.UUID.dump!(bundle_id)]
    )

    room = workroom(project, %{task_id: task})

    %{alice: alice, project: project, instance: instance, task: task, room: room, bundle_id: bundle_id}
  end

  test "creation derives canonical server action_key, replays identical binding, and enforces authoritative tuple", ctx do
    attrs = base(ctx, "review")

    assert {:ok, first, :created} = Gdd.create_intent(attrs, instance_cred(ctx))
    assert {:ok, second, :replayed} = Gdd.create_intent(attrs, instance_cred(ctx))
    assert first.id == second.id
    assert first.action_key == second.action_key
    assert first.state == "pending"
    assert Gdd.action_key(attrs) == first.action_key

    # Arbitrary caller-supplied mismatched action_key is rejected!
    assert {:error, :action_key_mismatch} =
             Gdd.create_intent(Map.put(attrs, :action_key, "gdd:stage:review:forgedkey1234"), instance_cred(ctx))

    assert {:error, :subject_frozen} =
             Gdd.create_intent(Map.put(attrs, :subject_commit_oid, @other_subject), instance_cred(ctx))

    assert {:error, :mode_generation_mismatch} =
             Gdd.create_intent(Map.put(attrs, :mode_generation, 9), instance_cred(ctx))

    # Tuple mismatch against task's authoritative contract_rev or check_policy_sha256 fails closed!
    assert {:error, :tuple_mismatch} =
             Gdd.create_intent(Map.put(attrs, :contract_rev, 99), instance_cred(ctx))

    assert {:error, :tuple_mismatch} =
             Gdd.create_intent(Map.put(attrs, :check_policy_sha256, :binary.copy(<<8>>, 32)), instance_cred(ctx))
  end

  test "admission verifies owning run/stage/subject/lease, separates replay_readback_only, and validates receipts", ctx do
    {:ok, intent, :created} = Gdd.create_intent(base(ctx, "review"), instance_cred(ctx))
    {other_instance, _token} = instance(user(%{"email" => "carol@example.com"}))

    wrong_kind_run = stage_run(ctx, "chat_turn", nil, "wake", @subject)
    wrong_stage_run = stage_run(ctx, "gdd_stage", "simplify", "stage", @subject)
    wrong_subject_run = stage_run(ctx, "gdd_stage", "review", "stage", @other_subject)
    valid_run = stage_run(ctx, "gdd_stage", "review", "stage", @subject)

    # Wrong run kind/stage/subject/task MUST fail closed at admission!
    assert {:error, :ownership_lost} = Gdd.admit_intent(intent.id, ctx.instance.id, wrong_kind_run.run_id)
    assert {:error, :ownership_lost} = Gdd.admit_intent(intent.id, ctx.instance.id, wrong_stage_run.run_id)
    assert {:error, :ownership_lost} = Gdd.admit_intent(intent.id, ctx.instance.id, wrong_subject_run.run_id)

    assert {:ok, admitted, :admitted} = Gdd.admit_intent(intent.id, ctx.instance.id, valid_run.run_id)
    assert admitted.state == "dispatch_admitted"

    # Same instance + same run replay returns :replay_readback_only (NOT fresh permission)!
    assert {:ok, _replayed, :replay_readback_only} =
             Gdd.admit_intent(intent.id, ctx.instance.id, valid_run.run_id)

    # Same instance + different run MUST fail closed!
    other_valid_run = stage_run(ctx, "gdd_stage", "review", "stage", @subject)
    assert {:error, :ownership_lost} = Gdd.admit_intent(intent.id, ctx.instance.id, other_valid_run.run_id)
    assert {:error, :ownership_lost} = Gdd.admit_intent(intent.id, other_instance.id, valid_run.run_id)

    # Empty receipt or wrong head OID MUST fail closed!
    assert {:error, :invalid_receipt} =
             record_intent_receipt(intent.id, ctx.instance.id, "succeeded", %{})

    assert {:error, :head_oid_mismatch} =
             record_intent_receipt(intent.id, ctx.instance.id, "succeeded", %{
               "verdict" => "approved",
               "passed" => true,
               "verified_head_oid" => @other_subject
             })

    # P1-02: review stage rejects negative verdicts ("changes_requested"/"rejected")!
    assert {:error, :unverified_readback} =
             record_intent_receipt(intent.id, ctx.instance.id, "succeeded", %{
               "verdict" => "changes_requested",
               "verified_head_oid" => @subject
             })

    assert {:error, :unverified_readback} =
             record_intent_receipt(intent.id, ctx.instance.id, "succeeded", %{
               "verdict" => "rejected",
               "verified_head_oid" => @subject
             })

    # P1-02: Bare passed: true or outcome: "clean" WITHOUT explicit verdict == "approved" MUST fail closed!
    assert {:error, :unverified_readback} =
             record_intent_receipt(intent.id, ctx.instance.id, "succeeded", %{
               "passed" => true,
               "outcome" => "clean",
               "verified_head_oid" => @subject
             })

    valid_receipt = %{"verdict" => "approved", "passed" => true, "verified_head_oid" => @subject}

    assert {:error, :unauthorized} =
             record_intent_receipt(intent.id, other_instance.id, "succeeded", valid_receipt)

    assert {:ok, settled, :accepted} =
             record_intent_receipt(intent.id, ctx.instance.id, "succeeded", valid_receipt)

    assert settled.state == "succeeded"

    # Positive settlement of review automatically enqueues the next durable stage (`gates`)!
    assert Repo.exists?(
             from(e in "execution_requests",
               where:
                 e.task_id == type(^ctx.task, :binary_id) and e.stage == "gates" and
                   e.disposition == "stage" and e.state == "pending"
             )
           )

    assert {:ok, _replayed, :replayed} =
             record_intent_receipt(intent.id, ctx.instance.id, "succeeded", valid_receipt)

    assert {:error, :idempotency_conflict} =
             record_intent_receipt(intent.id, ctx.instance.id, "succeeded", %{
               "passed" => true,
               "verified_head_oid" => @subject,
               "verdict" => "different"
             })
  end

  test "publish admission requires fresh validated review and gates receipts on the current authoritative tuple", ctx do
    # P1-05: Publish intent without complete destination/expected_author MUST fail closed at Create!
    assert {:error, :invalid_intent} = Gdd.create_intent(base(ctx, "publish"), instance_cred(ctx))

    {:ok, publish, :created} = Gdd.create_intent(publish_base(ctx), instance_cred(ctx))
    publish_run = stage_run(ctx, "external_effect", "publish", "stage", @subject)

    assert {:error, :fresh_stages_required} =
             Gdd.admit_intent(publish.id, ctx.instance.id, publish_run.run_id)

    for {stage, kind} <- [{"review", "gdd_stage"}, {"gates", "gate_check"}] do
      {:ok, intent, :created} = Gdd.create_intent(base(ctx, stage), instance_cred(ctx))
      run_fx = stage_run(ctx, kind, stage, "stage", @subject)
      {:ok, _admitted, :admitted} = Gdd.admit_intent(intent.id, ctx.instance.id, run_fx.run_id)

      rcpt =
        if stage == "review",
          do: %{"verdict" => "approved", "passed" => true, "verified_head_oid" => @subject},
          else: %{"passed" => true, "outcome" => "passed", "verified_head_oid" => @subject}

      {:ok, _settled, :accepted} =
        record_intent_receipt(intent.id, ctx.instance.id, "succeeded", rcpt)
    end

    assert {:ok, admitted, :admitted} =
             Gdd.admit_intent(publish.id, ctx.instance.id, publish_run.run_id)

    assert admitted.stage == "publish"

    # Publish settlement requires provider proof + exact head_oid equality!
    assert {:error, :unverified_readback} =
             record_intent_receipt(publish.id, ctx.instance.id, "succeeded", %{})

    assert {:error, :head_oid_mismatch} =
             record_intent_receipt(publish.id, ctx.instance.id, "succeeded", %{
               "provider" => "github",
               "outcome" => "created",
               "pr_number" => 41,
               "head_oid" => @other_subject,
               "verified_head_oid" => true
             })

    assert {:ok, settled_pub, :accepted} =
             record_intent_receipt(publish.id, ctx.instance.id, "succeeded", %{
               "provider" => "github",
               "outcome" => "created",
               "pr_number" => 41,
               "head_oid" => @subject,
               "verified_head_oid" => true
             })

    assert settled_pub.state == "succeeded"
  end

  test "publish admission rejects when task authoritative contract_rev or policy advances", ctx do
    for {stage, kind} <- [{"review", "gdd_stage"}, {"gates", "gate_check"}] do
      {:ok, intent, :created} = Gdd.create_intent(base(ctx, stage), instance_cred(ctx))
      run_fx = stage_run(ctx, kind, stage, "stage", @subject)
      {:ok, _admitted, :admitted} = Gdd.admit_intent(intent.id, ctx.instance.id, run_fx.run_id)

      rcpt =
        if stage == "review",
          do: %{"verdict" => "approved", "passed" => true, "verified_head_oid" => @subject},
          else: %{"passed" => true, "outcome" => "passed", "verified_head_oid" => @subject}

      {:ok, _settled, :accepted} =
        record_intent_receipt(intent.id, ctx.instance.id, "succeeded", rcpt)
    end

    {:ok, publish, :created} = Gdd.create_intent(publish_base(ctx), instance_cred(ctx))
    publish_run = stage_run(ctx, "external_effect", "publish", "stage", @subject)

    # Bump task's authoritative contract revision -> old publish intent MUST fail closed!
    Repo.update_all(
      from(t in "tasks", where: t.id == type(^ctx.task, :binary_id)),
      set: [current_contract_rev: 2]
    )

    assert {:error, :tuple_mismatch} =
             Gdd.admit_intent(publish.id, ctx.instance.id, publish_run.run_id)
  end

  test "trigger-mode publication admits only with a matching run from the same task", ctx do
    trigger_task = task(ctx.project, ctx.alice, %{execution_mode: "trigger", host_instance_id: ctx.instance.id})

    Repo.update_all(
      from(t in "tasks", where: t.id == type(^trigger_task, :binary_id)),
      set: [check_policy_sha256: @policy, active_bundle_revision_id: Ecto.UUID.dump!(ctx.bundle_id)]
    )

    trigger_room = workroom(ctx.project, %{task_id: trigger_task})
    wrong_task_run = stage_run(ctx, "external_effect", "publish", "stage", @subject)

    trigger_run =
      stage_run(
        %{ctx | task: trigger_task, room: trigger_room},
        "external_effect",
        "publish",
        "stage",
        @subject
      )

    {:ok, intent, :created} =
      Gdd.create_intent(
        %{
          task_id: trigger_task,
          mode_generation: 1,
          stage: "publish",
          subject_commit_oid: @subject,
          contract_rev: 1,
          check_policy_sha256: @policy,
          bundle_revision_id: ctx.bundle_id,
          destination: %{
            "provider" => "github",
            "repository" => "acme/widgets",
            "source_branch" => "symmetry/gdd/trig",
            "target_branch" => "main",
            "expected_author" => "symmetry-bot"
          }
        },
        instance_cred(ctx)
      )

    # Run from a DIFFERENT task MUST be rejected!
    assert {:error, :ownership_lost} =
             Gdd.admit_intent(intent.id, ctx.instance.id, wrong_task_run.run_id)

    assert {:ok, admitted, :admitted} =
             Gdd.admit_intent(intent.id, ctx.instance.id, trigger_run.run_id)

    assert admitted.state == "dispatch_admitted"
  end

  test "P1-02: nil task check_policy_sha256 is NEVER a wildcard, and aborted_before_send requires proof", ctx do
    unfrozen_task =
      task(ctx.project, ctx.alice, %{execution_mode: "gdd", mode_generation: 1, host_instance_id: ctx.instance.id})

    assert {:error, :tuple_mismatch} =
             Gdd.create_intent(
               %{
                 task_id: unfrozen_task,
                 mode_generation: 1,
                 stage: "review",
                 subject_commit_oid: @subject,
                 contract_rev: 1,
                 check_policy_sha256: @policy,
                 bundle_revision_id: ctx.bundle_id
               },
               instance_cred(ctx)
             )

    # P1-02: nil bundle_revision_id is NEVER accepted on Mode 2 create!
    assert {:error, :invalid_intent} =
             Gdd.create_intent(Map.put(base(ctx, "review"), :bundle_revision_id, nil), instance_cred(ctx))

    # P1-05: Destination is frozen immutably on Create (mismatched replay rejected, Admit cannot overwrite)!
    dest_a = %{
      "provider" => "github",
      "repository" => "acme/widgets",
      "source_branch" => "symmetry/gdd/b1",
      "target_branch" => "main",
      "expected_author" => "symmetry-bot"
    }

    dest_b = Map.put(dest_a, "repository", "evil/hijack")

    {:ok, pub_intent, :created} =
      Gdd.create_intent(Map.put(base(ctx, "publish"), :destination, dest_a), instance_cred(ctx))

    assert {:error, :idempotency_conflict} =
             Gdd.create_intent(Map.put(base(ctx, "publish"), :destination, dest_b), instance_cred(ctx))

    pub_run = stage_run(ctx, "external_effect", "publish", "stage", @subject)

    for {stage, kind} <- [{"review", "gdd_stage"}, {"gates", "gate_check"}] do
      {:ok, dep, :created} = Gdd.create_intent(base(ctx, stage), instance_cred(ctx))
      dep_run = stage_run(ctx, kind, stage, "stage", @subject)
      {:ok, _, :admitted} = Gdd.admit_intent(dep.id, ctx.instance.id, dep_run.run_id)

      rcpt =
        if stage == "review",
          do: %{"verdict" => "approved", "passed" => true, "verified_head_oid" => @subject},
          else: %{"passed" => true, "outcome" => "passed", "verified_head_oid" => @subject}

      {:ok, _, :accepted} = record_intent_receipt(dep.id, ctx.instance.id, "succeeded", rcpt)
    end

    assert {:error, :destination_immutable} =
             Gdd.admit_intent(pub_intent.id, ctx.instance.id, pub_run.run_id, destination: dest_b)

    {:ok, _admitted, :admitted} = Gdd.admit_intent(pub_intent.id, ctx.instance.id, pub_run.run_id)

    # P1-05: While the admitted sender's run lease is LIVE and fresh, readback discovery MUST NOT
    # surface the active `dispatch_admitted` row — EVEN IF `updated_at` is > 120s old! —
    # and a concurrent no-marker readback MUST NOT fence it!
    Repo.update_all(
      from(g in "gdd_stage_intents", where: g.id == type(^pub_intent.id, :binary_id)),
      set: [updated_at: DateTime.shift(DateTime.utc_now(), minute: -5)]
    )

    assert [] = Gdd.list_intents_for_instance(ctx.instance.id, limit: 1)

    assert {:ok, still_admitted, :replayed} =
             Gdd.reconcile_intent(pub_intent.id, ctx.instance.id, "unknown_needs_readback", %{
               "provider" => "github",
               "outcome" => "unverified",
               "detail" => "concurrent poll saw no marker yet"
             })

    assert still_admitted.state == "dispatch_admitted"

    # Once the sender's lease expires (simulating crash after admission before receipt),
    # the stale `dispatch_admitted` publish intent IS discoverable AND reconcilable!
    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^pub_run.run_id, :binary_id)),
      set: [expires_at: DateTime.shift(DateTime.utc_now(), minute: -10)]
    )

    assert [%{id: found_id, state: "dispatch_admitted"}] =
             Gdd.list_intents_for_instance(ctx.instance.id, limit: 1)

    assert found_id == pub_intent.id

    # Reconciling aborted_before_send with an empty map MUST fail closed!
    assert {:error, :unverified_readback} =
             Gdd.reconcile_intent(pub_intent.id, ctx.instance.id, "aborted_before_send", %{})

    assert {:ok, reconciled, :accepted} =
             Gdd.reconcile_intent(pub_intent.id, ctx.instance.id, "aborted_before_send", %{
               "provider" => "github",
               "outcome" => "aborted_before_send",
               "aborted_phase" => "pre_push",
               "detail" => "local journal prevented send"
             })

    assert reconciled.state == "aborted_before_send"
  end

  test "P1-01: gates stage requires BOTH passed == true AND outcome == passed", ctx do
    {:ok, gate_intent, :created} = Gdd.create_intent(base(ctx, "gates"), instance_cred(ctx))
    gate_run = stage_run(ctx, "gate_check", "gates", "stage", @subject)
    {:ok, _, :admitted} = Gdd.admit_intent(gate_intent.id, ctx.instance.id, gate_run.run_id)

    # passed: false + outcome: "passed" MUST fail closed!
    assert {:error, :unverified_readback} =
             record_intent_receipt(gate_intent.id, ctx.instance.id, "succeeded", %{
               "passed" => false,
               "outcome" => "passed",
               "verified_head_oid" => @subject
             })

    # passed: true WITHOUT outcome: "passed" MUST fail closed!
    assert {:error, :unverified_readback} =
             record_intent_receipt(gate_intent.id, ctx.instance.id, "succeeded", %{
               "passed" => true,
               "verified_head_oid" => @subject
             })

    assert {:ok, settled, :accepted} =
             record_intent_receipt(gate_intent.id, ctx.instance.id, "succeeded", %{
               "passed" => true,
               "outcome" => "passed",
               "verified_head_oid" => @subject
             })

    assert settled.state == "succeeded"
  end

  test "P1-05: monotonic positive ACK equivalence handles BOTH already_issued->succeeded and succeeded->already_issued",
       ctx do
    for {stage, kind} <- [{"review", "gdd_stage"}, {"gates", "gate_check"}] do
      {:ok, dep, :created} = Gdd.create_intent(base(ctx, stage), instance_cred(ctx))
      dep_run = stage_run(ctx, kind, stage, "stage", @subject)
      {:ok, _, :admitted} = Gdd.admit_intent(dep.id, ctx.instance.id, dep_run.run_id)

      rcpt =
        if stage == "review",
          do: %{"verdict" => "approved", "passed" => true, "verified_head_oid" => @subject},
          else: %{"passed" => true, "outcome" => "passed", "verified_head_oid" => @subject}

      {:ok, _, :accepted} = record_intent_receipt(dep.id, ctx.instance.id, "succeeded", rcpt)
    end

    # Ordering A: readback wins with `already_issued` ("found"), then fresh sender submits `succeeded` ("created").
    {:ok, pub_a, :created} = Gdd.create_intent(publish_base(ctx), instance_cred(ctx))
    run_a = stage_run(ctx, "external_effect", "publish", "stage", @subject)
    {:ok, _, :admitted} = Gdd.admit_intent(pub_a.id, ctx.instance.id, run_a.run_id)

    found_rcpt = %{
      "provider" => "github",
      "outcome" => "found",
      "pr_number" => 77,
      "head_oid" => @subject,
      "source_ref" => "refs/heads/symmetry/gdd/p1",
      "base_ref" => "refs/heads/main",
      "actor" => "symmetry-bot",
      "verified_head_oid" => true
    }

    created_rcpt = Map.put(found_rcpt, "outcome", "created")

    assert {:ok, settled_a, :accepted} =
             Gdd.reconcile_intent(pub_a.id, ctx.instance.id, "already_issued", found_rcpt)

    assert settled_a.state == "already_issued"

    assert {:ok, replayed_a, :replayed} =
             record_intent_receipt(pub_a.id, ctx.instance.id, "succeeded", created_rcpt)

    assert replayed_a.id == pub_a.id

    # Conflicting pr_number MUST STILL fail with :idempotency_conflict!
    assert {:error, :idempotency_conflict} =
             record_intent_receipt(pub_a.id, ctx.instance.id, "succeeded", Map.put(created_rcpt, "pr_number", 99))

    # Ordering B: fresh sender wins with `succeeded` ("created"), then readback arrives with `already_issued` ("found").
    task_b =
      task(ctx.project, ctx.alice, %{execution_mode: "trigger", mode_generation: 1, host_instance_id: ctx.instance.id})

    Repo.update_all(
      from(t in "tasks", where: t.id == type(^task_b, :binary_id)),
      set: [check_policy_sha256: @policy, active_bundle_revision_id: Ecto.UUID.dump!(ctx.bundle_id)]
    )

    room_b = workroom(ctx.project, %{task_id: task_b})
    run_b = stage_run(%{ctx | task: task_b, room: room_b}, "external_effect", "publish", "stage", @subject)

    {:ok, pub_b, :created} =
      Gdd.create_intent(
        %{
          task_id: task_b,
          mode_generation: 1,
          stage: "publish",
          subject_commit_oid: @subject,
          contract_rev: 1,
          check_policy_sha256: @policy,
          bundle_revision_id: ctx.bundle_id,
          destination: %{
            "provider" => "github",
            "repository" => "acme/widgets",
            "source_branch" => "symmetry/gdd/p2",
            "target_branch" => "main",
            "expected_author" => "symmetry-bot"
          }
        },
        instance_cred(ctx)
      )

    {:ok, _, :admitted} = Gdd.admit_intent(pub_b.id, ctx.instance.id, run_b.run_id)
    assert {:ok, settled_b, :accepted} = record_intent_receipt(pub_b.id, ctx.instance.id, "succeeded", created_rcpt)
    assert settled_b.state == "succeeded"

    assert {:ok, replayed_b, :replayed} =
             Gdd.reconcile_intent(pub_b.id, ctx.instance.id, "already_issued", found_rcpt)

    assert replayed_b.id == pub_b.id

    # P1-05: Normalized actor identity convergence (case-insensitive GUID match across create & readback).
    guid_upper = "A1B2C3D4-E5F6-4700-8000-000000000042"
    guid_lower = String.downcase(guid_upper)

    task_c =
      task(ctx.project, ctx.alice, %{execution_mode: "trigger", mode_generation: 1, host_instance_id: ctx.instance.id})

    Repo.update_all(
      from(t in "tasks", where: t.id == type(^task_c, :binary_id)),
      set: [check_policy_sha256: @policy, active_bundle_revision_id: Ecto.UUID.dump!(ctx.bundle_id)]
    )

    room_c = workroom(ctx.project, %{task_id: task_c})
    run_c = stage_run(%{ctx | task: task_c, room: room_c}, "external_effect", "publish", "stage", @subject)

    {:ok, pub_c, :created} =
      Gdd.create_intent(
        %{
          task_id: task_c,
          mode_generation: 1,
          stage: "publish",
          subject_commit_oid: @subject,
          contract_rev: 1,
          check_policy_sha256: @policy,
          bundle_revision_id: ctx.bundle_id,
          destination: %{
            "provider" => "azure_devops",
            "organization" => "acme",
            "project" => "core",
            "repository_id" => "repo-1",
            "source_branch" => "symmetry/gdd/p3",
            "target_branch" => "main",
            "expected_author" => guid_lower
          }
        },
        instance_cred(ctx)
      )

    {:ok, _, :admitted} = Gdd.admit_intent(pub_c.id, ctx.instance.id, run_c.run_id)

    ado_created = %{
      "provider" => "azure_devops",
      "outcome" => "created",
      "pr_number" => 88,
      "head_oid" => @subject,
      "source_ref" => "refs/heads/symmetry/gdd/p3",
      "base_ref" => "refs/heads/main",
      "actor" => guid_upper,
      "verified_source_ref" => true
    }

    ado_found = Map.merge(ado_created, %{"outcome" => "found", "actor" => guid_lower})
    assert {:ok, _, :accepted} = record_intent_receipt(pub_c.id, ctx.instance.id, "succeeded", ado_created)
    assert {:ok, _, :replayed} = Gdd.reconcile_intent(pub_c.id, ctx.instance.id, "already_issued", ado_found)

    # P1-01: Writer stage `simplify` can freeze a NEW output commit OID distinct from `implement`!
    task_d = task(ctx.project, ctx.alice, %{execution_mode: "gdd", mode_generation: 1, host_instance_id: ctx.instance.id})

    Repo.update_all(
      from(t in "tasks", where: t.id == type(^task_d, :binary_id)),
      set: [check_policy_sha256: @policy, active_bundle_revision_id: Ecto.UUID.dump!(ctx.bundle_id)]
    )

    room_d = workroom(ctx.project, %{task_id: task_d})
    impl_run = stage_run(%{ctx | task: task_d, room: room_d}, "gdd_stage", "implement", "stage", @subject)

    {:ok, impl_intent, :created} =
      Gdd.create_intent(Map.put(base(ctx, "implement"), :task_id, task_d), instance_cred(ctx))

    {:ok, _, :admitted} = Gdd.admit_intent(impl_intent.id, ctx.instance.id, impl_run.run_id)

    {:ok, _, :accepted} =
      record_intent_receipt(impl_intent.id, ctx.instance.id, "succeeded", %{
        "passed" => true,
        "verified_head_oid" => @subject
      })

    simp_run = stage_run(%{ctx | task: task_d, room: room_d}, "gdd_stage", "simplify", "stage", nil)
    assert {:ok, _} = Gdd.freeze_run_subject(simp_run.run_id, ctx.instance.id, @other_subject)

    assert {:ok, simp_intent, :created} =
             Gdd.create_intent(
               Map.merge(base(ctx, "simplify"), %{task_id: task_d, subject_commit_oid: @other_subject}),
               instance_cred(ctx)
             )

    {:ok, _, :admitted} = Gdd.admit_intent(simp_intent.id, ctx.instance.id, simp_run.run_id)

    {:ok, _, :accepted} =
      record_intent_receipt(simp_intent.id, ctx.instance.id, "succeeded", %{
        "passed" => true,
        "verified_head_oid" => @other_subject
      })

    rev_seed =
      Repo.one!(
        from(e in "execution_requests",
          where: e.task_id == type(^task_d, :binary_id) and e.stage == "review",
          select: e.seed_payload
        )
      )

    assert rev_seed["subject_commit_oid"] == @other_subject
  end

  test "P1-01 & P1-04: real Control settles failed gate receipt even after run fails (loss before commit/ACK), and attests isolated VCS custody",
       ctx do
    # P1-01: Create + admit a real `gates` intent, settle the owning run as `failed`
    # (simulating network loss of the failed gate receipt before Control committed),
    # then replay the durable `failed` effect receipt via Runs.record_effect_receipt/3!
    gate_run = stage_run(ctx, "gate_check", "gates", "stage", @subject)
    {:ok, gate_intent, :created} = Gdd.create_intent(base(ctx, "gates"), instance_cred(ctx))
    {:ok, admitted_gate, :admitted} = Gdd.admit_intent(gate_intent.id, ctx.instance.id, gate_run.run_id)
    assert admitted_gate.state == "dispatch_admitted"

    inst_cred = %Credential{kind: :instance_token, instance_id: ctx.instance.id}

    # Settle owning run as failed FIRST (modeling transient loss of the failed intent PUT before commit)
    term_body = %{
      "schema_version" => "symmetry.v2.terminal_transition",
      "generation" => 1,
      "claim_id" => gate_run.claim_id,
      "transition_id" => "gate-fail-term-1",
      "state" => "failed",
      "runtime_epoch" => 0,
      "outcome" => %{"exit_code" => 1}
    }

    assert {:ok, {:accepted, _}} = Runs.settle_terminal(gate_run.run_id, "gate-fail-term-1", term_body, inst_cred)

    fail_receipt_body = %{
      "schema_version" => "symmetry.v2.gdd_stage_receipt",
      "action_key" => gate_intent.action_key,
      "task_id" => ctx.task,
      "stage" => "gates",
      "subject_commit_oid" => @subject,
      "state" => "failed",
      "remote_receipt" => %{
        "outcome" => "failed",
        "passed" => false,
        "verified_head_oid" => @subject,
        "failure_code" => "gates_rejected_by_verdict"
      }
    }

    # 1. Loss before commit -> replay after run already failed MUST settle cleanly to `failed`!
    assert {:ok, {:accepted, %{"outcome" => "accepted"}}} =
             Runs.record_effect_receipt(gate_intent.action_key, fail_receipt_body, inst_cred)

    # 2. Loss before ACK -> exact replay MUST return `:replayed` idempotently!
    assert {:ok, {:replayed, %{"outcome" => "replayed"}}} =
             Runs.record_effect_receipt(gate_intent.action_key, fail_receipt_body, inst_cred)

    [stored_gate] = Enum.filter(Gdd.intents(ctx.task), &(&1.id == gate_intent.id))
    assert stored_gate.state == "failed"

    # P1-04: Control-attested isolated VCS custody defaults false and requires explicit operator attestation!
    {auto_inst, _} = instance(ctx.alice, %{instance_kind: "automation"})
    assert auto_inst.isolated_vcs_custody_verified == false

    # Non-automation member instance CANNOT receive isolated VCS custody attestation!
    assert {:error, :automation_instance_required} =
             Accounts.attest_isolated_vcs_custody(ctx.instance.id, ctx.alice.id, %{
               verified: true,
               provider: "github",
               principal: "symmetry-bot"
             })

    # Bare boolean true without provider/principal MUST fail closed!
    assert {:error, :invalid_custody_attestation} =
             Accounts.attest_isolated_vcs_custody(auto_inst.id, ctx.alice.id, true)

    # Before attestation, admitted publish intent reports `isolated_vcs_custody_verified: false`.
    task_p = task(ctx.project, ctx.alice, %{execution_mode: "gdd", mode_generation: 1, host_instance_id: ctx.instance.id})

    Repo.update_all(
      from(t in "tasks", where: t.id == type(^task_p, :binary_id)),
      set: [check_policy_sha256: @policy, active_bundle_revision_id: Ecto.UUID.dump!(ctx.bundle_id)]
    )

    room_p = workroom(ctx.project, %{task_id: task_p})
    p_ctx = %{ctx | task: task_p, room: room_p, instance: auto_inst}

    for {st, kd} <- [{"review", "gdd_stage"}, {"gates", "gate_check"}] do
      {:ok, it, :created} = Gdd.create_intent(Map.put(base(ctx, st), :task_id, task_p), instance_cred(ctx))
      r = stage_run(p_ctx, kd, st, "stage", @subject)
      {:ok, _, :admitted} = Gdd.admit_intent(it.id, auto_inst.id, r.run_id)

      rc =
        if st == "review",
          do: %{"verdict" => "approved", "verified_head_oid" => @subject},
          else: %{"passed" => true, "outcome" => "passed", "verified_head_oid" => @subject}

      {:ok, _, :accepted} = record_intent_receipt(it.id, auto_inst.id, "succeeded", rc)
    end

    {:ok, pub_intent, :created} =
      Gdd.create_intent(Map.put(publish_base(ctx), :task_id, task_p), instance_cred(ctx))

    pub_run = stage_run(p_ctx, "external_effect", "publish", "stage", @subject)
    {:ok, adm_unattested, :admitted} = Gdd.admit_intent(pub_intent.id, auto_inst.id, pub_run.run_id)
    assert adm_unattested.isolated_vcs_custody_verified == false

    # Operator attests isolated VCS custody -> admission now attests `isolated_vcs_custody_verified: true`!
    assert {:ok, attested} =
             Accounts.attest_isolated_vcs_custody(auto_inst.id, ctx.alice.id, %{
               verified: true,
               provider: "github",
               principal: "symmetry-bot",
               credential_fingerprint: "fp-v1"
             })

    assert attested.isolated_vcs_custody_verified == true
    assert attested.isolated_vcs_provider == "github"
    assert attested.isolated_vcs_principal == "symmetry-bot"
    assert attested.isolated_vcs_credential_fingerprint == "fp-v1"

    # Fresh publish admission on a brand-new task receives full bound custody attestation!
    task_fresh =
      task(ctx.project, ctx.alice, %{execution_mode: "gdd", mode_generation: 1, host_instance_id: ctx.instance.id})

    Repo.update_all(
      from(t in "tasks", where: t.id == type(^task_fresh, :binary_id)),
      set: [check_policy_sha256: @policy, active_bundle_revision_id: Ecto.UUID.dump!(ctx.bundle_id)]
    )

    room_fresh = workroom(ctx.project, %{task_id: task_fresh})
    fresh_ctx = %{ctx | task: task_fresh, room: room_fresh, instance: auto_inst}

    for {st, kd} <- [{"review", "gdd_stage"}, {"gates", "gate_check"}] do
      {:ok, it, :created} = Gdd.create_intent(Map.put(base(ctx, st), :task_id, task_fresh), instance_cred(ctx))
      r = stage_run(fresh_ctx, kd, st, "stage", @subject)
      {:ok, _, :admitted} = Gdd.admit_intent(it.id, auto_inst.id, r.run_id)

      rc =
        if st == "review",
          do: %{"verdict" => "approved", "verified_head_oid" => @subject},
          else: %{"passed" => true, "outcome" => "passed", "verified_head_oid" => @subject}

      {:ok, _, :accepted} = record_intent_receipt(it.id, auto_inst.id, "succeeded", rc)
    end

    {:ok, fresh_pub_intent, :created} =
      Gdd.create_intent(Map.put(publish_base(ctx), :task_id, task_fresh), instance_cred(ctx))

    fresh_pub_run = stage_run(fresh_ctx, "external_effect", "publish", "stage", @subject)
    {:ok, adm_fresh, :admitted} = Gdd.admit_intent(fresh_pub_intent.id, auto_inst.id, fresh_pub_run.run_id)
    assert adm_fresh.isolated_vcs_custody_verified == true
    assert adm_fresh.isolated_vcs_provider == "github"
    assert adm_fresh.isolated_vcs_principal == "symmetry-bot"
    assert adm_fresh.isolated_vcs_credential_fingerprint == "fp-v1"

    # P1-04: Revoking the automation instance MUST clear isolated VCS custody attestation!
    assert :ok = Accounts.revoke_instance(auto_inst.id, ctx.alice.id)
    revoked = Repo.get!(SymmetryControl.Accounts.Instance, auto_inst.id)
    assert revoked.isolated_vcs_custody_verified == false
    assert is_nil(revoked.isolated_vcs_provider)
    assert is_nil(revoked.isolated_vcs_principal)
    assert is_nil(revoked.isolated_vcs_credential_fingerprint)

    # Re-enrolling a revoked incarnation (even if old custody columns were still present in DB)
    # MUST clear isolated VCS custody attestation via real Entra-verified re_enroll_instance/3!
    # Re-seed custody on the revoked row to prove re-enrollment itself ALSO clears it unconditionally.
    Repo.update_all(
      from(i in "instances", where: i.id == type(^auto_inst.id, :binary_id)),
      set: [
        isolated_vcs_custody_verified: true,
        isolated_vcs_provider: "github",
        isolated_vcs_principal: "symmetry-bot",
        isolated_vcs_credential_fingerprint: "fp-stale"
      ]
    )

    key = SymmetryControl.TestKeys.generate()

    jwks_srv =
      start_supervised!(
        {Bandit, plug: {SymmetryControl.TestJwksPlug, %{"keys" => [key.jwk]}}, port: 0, ip: {127, 0, 0, 1}}
      )

    {:ok, {_addr, jwks_port}} = ThousandIsland.listener_info(jwks_srv)
    alice_user = Repo.get!(SymmetryControl.Accounts.User, ctx.alice.id)
    prev_entra = Application.get_env(:symmetry_control, :entra)
    tenant = alice_user.entra_tid
    client_id = "11111111-2222-3333-4444-555555555555"

    Application.put_env(:symmetry_control, :entra,
      tenant_id: tenant,
      allowed_tenant_ids: [tenant],
      client_id: client_id,
      required_group_id: nil,
      clock_skew_seconds: 60,
      group_revalidation_seconds: 86_400,
      jwks_url: "http://127.0.0.1:#{jwks_port}/jwks",
      issuer: "https://login.microsoftonline.com/#{tenant}/v2.0"
    )

    on_exit(fn -> Application.put_env(:symmetry_control, :entra, prev_entra) end)
    start_supervised!({SymmetryControl.Accounts.EntraJwks, first_fetch_sync: true, time_interval: 60_000})

    now_sec = System.system_time(:second)

    reenroll_jwt =
      SymmetryControl.TestKeys.sign(key, %{
        "iss" => "https://login.microsoftonline.com/#{tenant}/v2.0",
        "aud" => client_id,
        "azp" => client_id,
        "tid" => tenant,
        "oid" => alice_user.entra_oid,
        "sub" => "sub-#{alice_user.entra_oid}",
        "ver" => "2.0",
        "scp" => "Instance.Enroll",
        "idtyp" => "user",
        "preferred_username" => alice_user.email,
        "name" => alice_user.display_name,
        "iat" => now_sec - 5,
        "nbf" => now_sec - 5,
        "exp" => now_sec + 300
      })

    assert {:ok, %{instance: reenrolled}} =
             Accounts.re_enroll_instance(auto_inst.id, reenroll_jwt, %{
               instance_kind: "automation",
               hostname: auto_inst.hostname,
               os: auto_inst.os,
               arch: auto_inst.arch,
               machine_fingerprint: auto_inst.machine_fingerprint
             })

    assert reenrolled.id == auto_inst.id
    assert is_nil(reenrolled.revoked_at)
    assert reenrolled.isolated_vcs_custody_verified == false
    assert is_nil(reenrolled.isolated_vcs_provider)
    assert is_nil(reenrolled.isolated_vcs_principal)
    assert is_nil(reenrolled.isolated_vcs_credential_fingerprint)

    # P1-01: Positive receipt replay after run settled `succeeded` (loss before commit/ACK) converges!
    rev_run = stage_run(ctx, "gdd_stage", "review", "stage", @subject)
    {:ok, rev_intent, :created} = Gdd.create_intent(base(ctx, "review"), instance_cred(ctx))
    {:ok, _, :admitted} = Gdd.admit_intent(rev_intent.id, ctx.instance.id, rev_run.run_id)

    succ_term = %{
      "schema_version" => "symmetry.v2.terminal_transition",
      "generation" => 1,
      "claim_id" => rev_run.claim_id,
      "transition_id" => "rev-succ-term-1",
      "state" => "succeeded",
      "runtime_epoch" => 0,
      "outcome" => %{"exit_code" => 0}
    }

    assert {:ok, {:accepted, _}} = Runs.settle_terminal(rev_run.run_id, "rev-succ-term-1", succ_term, inst_cred)

    succ_receipt = %{
      "schema_version" => "symmetry.v2.gdd_stage_receipt",
      "action_key" => rev_intent.action_key,
      "task_id" => ctx.task,
      "stage" => "review",
      "subject_commit_oid" => @subject,
      "state" => "succeeded",
      "remote_receipt" => %{"verdict" => "approved", "verified_head_oid" => @subject}
    }

    assert {:ok, {:accepted, %{"outcome" => "accepted"}}} =
             Runs.record_effect_receipt(rev_intent.action_key, succ_receipt, inst_cred)
  end

  defp base(ctx, stage) do
    %{
      task_id: ctx.task,
      mode_generation: 1,
      stage: stage,
      subject_commit_oid: @subject,
      contract_rev: 1,
      check_policy_sha256: @policy,
      bundle_revision_id: ctx.bundle_id
    }
  end

  defp publish_base(ctx) do
    Map.put(base(ctx, "publish"), :destination, %{
      "provider" => "github",
      "repository" => "acme/widgets",
      "source_branch" => "symmetry/gdd/p1",
      "target_branch" => "main",
      "expected_author" => "symmetry-bot"
    })
  end

  defp instance_cred(ctx), do: %Credential{kind: :instance_token, instance_id: ctx.instance.id}

  defp record_intent_receipt(intent_id, instance_id, state, receipt) do
    intent =
      Repo.one!(
        from(g in "gdd_stage_intents",
          where: g.id == type(^intent_id, :binary_id),
          select: %{
            action_key: g.action_key,
            task_id: g.task_id,
            stage: g.stage,
            subject_commit_oid: g.subject_commit_oid
          }
        )
      )

    body = %{
      "schema_version" => "symmetry.v2.gdd_stage_receipt",
      "action_key" => intent.action_key,
      "task_id" => Ecto.UUID.load!(intent.task_id),
      "stage" => intent.stage,
      "subject_commit_oid" => intent.subject_commit_oid,
      "state" => state,
      "remote_receipt" => receipt
    }

    case Intents.record_receipt(intent.action_key, body, %Credential{kind: :instance_token, instance_id: instance_id}) do
      {:ok, {tag, _payload}} -> {:ok, fetch_intent!(intent_id), tag}
      {:error, reason} -> {:error, reason}
    end
  end

  defp fetch_intent!(intent_id) do
    row =
      Repo.one!(
        from(g in "gdd_stage_intents",
          where: g.id == type(^intent_id, :binary_id),
          select:
            map(g, [
              :id,
              :task_id,
              :mode_generation,
              :stage,
              :subject_commit_oid,
              :contract_rev,
              :check_policy_sha256,
              :bundle_revision_id,
              :admitted_instance_id,
              :admitted_run_id,
              :action_key,
              :state,
              :remote_receipt
            ])
        )
      )

    %{
      row
      | id: Ecto.UUID.load!(row.id),
        task_id: Ecto.UUID.load!(row.task_id),
        bundle_revision_id: Ecto.UUID.load!(row.bundle_revision_id),
        admitted_instance_id: Ecto.UUID.load!(row.admitted_instance_id),
        admitted_run_id: Ecto.UUID.load!(row.admitted_run_id)
    }
  end

  defp stage_run(ctx, kind, stage, disposition, subject_oid) do
    fx =
      run(ctx.instance, ctx.alice, ctx.room, %{
        task_id: ctx.task,
        kind: kind,
        disposition: disposition,
        access_mode: "readonly"
      })

    Repo.update_all(
      from(e in "execution_requests", where: e.id == type(^fx.request_id, :binary_id)),
      set: [stage: stage]
    )

    Repo.update_all(
      from(r in "runs", where: r.id == type(^fx.run_id, :binary_id)),
      set: [subject_commit_oid: subject_oid, bundle_revision_id: Ecto.UUID.dump!(ctx.bundle_id)]
    )

    fx
  end
end
