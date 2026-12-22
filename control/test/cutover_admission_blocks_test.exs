defmodule SymmetryControlWeb.CutoverAdmissionBlocksTest do
  use SymmetryControl.ConnCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.AutomationFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Cutover
  alias SymmetryControl.Gdd
  alias SymmetryControl.PrReview
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.SnapshotRelay

  @subject String.duplicate("1", 40)
  @base String.duplicate("2", 40)
  @policy :binary.copy(<<7>>, 32)

  setup do
    :ok = SymmetryControl.CutoverTestSupport.reset_store!()
    :ok
  end

  test "PR review fresh admission is blocked during drain while readback replay and receipt settlement stay available" do
    alice = user()
    project_id = project()
    {poster, poster_token} = dedicated_poster(alice, "github", "symmetry-bot")
    repository_id = repository(project_id, %{full_name: "acme/widgets", external_id: "repo-pr-block"})
    task_id = task(project_id, alice, %{execution_mode: "trigger"})
    request_id = Ecto.UUID.generate()
    action_key = "prreview:submit:#{Base.encode16(:crypto.strong_rand_bytes(20), case: :lower)}"
    now = DateTime.utc_now()

    Repo.insert_all("pr_review_requests", [
      %{
        id: UUID.dump!(request_id),
        repository_id: UUID.dump!(repository_id),
        task_id: UUID.dump!(task_id),
        provider: "github",
        pr_number: 12,
        base_oid: @base,
        head_oid: @subject,
        is_draft: false,
        trigger_policy_rev: 1,
        semantic_key: "pr-drain-#{request_id}",
        action_key: action_key,
        mode_generation: 1,
        assigned_poster_instance_id: UUID.dump!(poster.id),
        state: "awaiting_poster",
        runner_profile: "tool_free_api_v1",
        review_body: "Symmetry automated review.",
        reviewed_head_oid: @subject,
        inserted_at: now,
        updated_at: now
      }
    ])

    assert {:ok, %{"drain_id" => _}} = Cutover.enter_drain(user_credential(alice))

    assert {:error, :cutover_drain_active} = PrReview.admit(request_id, poster.id, skip_live_check: true)

    assert Repo.one!(
             from(r in "pr_review_requests", where: r.id == type(^request_id, :binary_id), select: r.state)
           ) == "awaiting_poster"

    Repo.update_all(
      from(r in "pr_review_requests", where: r.id == type(^request_id, :binary_id)),
      set: [
        state: "potentially_issued",
        admitted_instance_id: UUID.dump!(poster.id),
        admitted_poster_actor: "symmetry-bot"
      ]
    )

    assert {:ok, submission, :replay_readback_only} = PrReview.admit(request_id, poster.id)
    assert submission["action_key"] == action_key
    assert submission["admission_disposition"] == "replay_readback_only"

    accepted =
      build_conn()
      |> send_bearer(poster_token)
      |> json_put("/api/v2/receipts/pr-reviews/#{action_key}", %{
        "schema_version" => "symmetry.v2.gdd_publication_result",
        "action_key" => action_key,
        "task_id" => task_id,
        "stage" => "review",
        "subject_commit_oid" => @subject,
        "state" => "succeeded",
        "remote_receipt" => %{
          "provider" => "github",
          "outcome" => "posted",
          "actor" => "symmetry-bot",
          "pr_number" => 12,
          "commit_oid" => @subject,
          "head_oid" => @subject,
          "review_id" => 91,
          "verification" => "commit_bound",
          "verified_head_oid" => true
        }
      })

    assert accepted.status == 200
    assert json_body(accepted)["state"] == "succeeded"

    assert Repo.one!(
             from(r in "pr_review_requests", where: r.id == type(^request_id, :binary_id), select: r.state)
           ) == "succeeded"
  end

  test "GDD fresh intent admission is blocked during drain while readback replay, reconcile, and receipt stay available" do
    alice = user()
    project_id = project()
    {instance, instance_token} = instance(alice)
    bundle_id = bundle_revision()

    task_id =
      task(project_id, alice, %{
        execution_mode: "gdd",
        mode_generation: 1,
        title: "Cutover GDD task",
        host_instance_id: instance.id
      })

    Repo.update_all(
      from(t in "tasks", where: t.id == type(^task_id, :binary_id)),
      set: [check_policy_sha256: @policy, active_bundle_revision_id: UUID.dump!(bundle_id)]
    )

    room_id = workroom(project_id, %{task_id: task_id})

    base_attrs = fn stage ->
      %{
        task_id: task_id,
        mode_generation: 1,
        stage: stage,
        subject_commit_oid: @subject,
        contract_rev: 1,
        check_policy_sha256: @policy,
        bundle_revision_id: bundle_id
      }
    end

    stage_run = fn stage ->
      kind = if stage == "gates", do: "gate_check", else: "gdd_stage"

      fx =
        run(instance, alice, room_id, %{
          task_id: task_id,
          kind: kind,
          disposition: "stage",
          access_mode: "readonly"
        })

      Repo.update_all(
        from(e in "execution_requests", where: e.id == type(^fx.request_id, :binary_id)),
        set: [stage: stage]
      )

      Repo.update_all(
        from(r in "runs", where: r.id == type(^fx.run_id, :binary_id)),
        set: [subject_commit_oid: @subject, bundle_revision_id: UUID.dump!(bundle_id)]
      )

      fx
    end

    fence_opts = fn run_fx ->
      [fence: %{claim_id: run_fx.claim_id, generation: run_fx.generation, runtime_epoch: 0}]
    end

    {:ok, fresh_intent, :created} = Gdd.create_intent(base_attrs.("review"), instance_credential(instance))
    fresh_run = stage_run.("review")
    {:ok, replay_intent, :created} = Gdd.create_intent(base_attrs.("gates"), instance_credential(instance))
    replay_run = stage_run.("gates")
    {:ok, reconcile_intent, :created} = Gdd.create_intent(base_attrs.("simplify"), instance_credential(instance))
    reconcile_run = stage_run.("simplify")

    assert {:ok, %{"drain_id" => _}} = Cutover.enter_drain(user_credential(alice))

    assert {:error, :cutover_drain_active} =
             Gdd.admit_intent(fresh_intent.id, instance.id, fresh_run.run_id, fence_opts.(fresh_run))

    assert Repo.one!(
             from(g in "gdd_stage_intents",
               where: g.id == type(^fresh_intent.id, :binary_id),
               select: g.state
             )
           ) == "pending"

    Repo.update_all(
      from(g in "gdd_stage_intents", where: g.id == type(^replay_intent.id, :binary_id)),
      set: [
        state: "dispatch_admitted",
        admitted_instance_id: UUID.dump!(instance.id),
        admitted_run_id: UUID.dump!(replay_run.run_id)
      ]
    )

    assert {:ok, replayed_intent, :replay_readback_only} =
             Gdd.admit_intent(replay_intent.id, instance.id, replay_run.run_id, fence_opts.(replay_run))

    assert replayed_intent.state == "dispatch_admitted"

    receipt_resp =
      build_conn()
      |> send_bearer(instance_token)
      |> json_put("/api/v2/receipts/effects/#{replay_intent.action_key}", %{
        "schema_version" => "symmetry.v2.gdd_stage_receipt",
        "action_key" => replay_intent.action_key,
        "task_id" => task_id,
        "stage" => "gates",
        "subject_commit_oid" => @subject,
        "state" => "succeeded",
        "remote_receipt" => %{
          "passed" => true,
          "outcome" => "passed",
          "verified_head_oid" => @subject
        }
      })

    assert receipt_resp.status == 200
    assert json_body(receipt_resp)["outcome"] == "accepted"

    Repo.update_all(
      from(g in "gdd_stage_intents", where: g.id == type(^reconcile_intent.id, :binary_id)),
      set: [
        state: "unknown_needs_readback",
        admitted_instance_id: UUID.dump!(instance.id),
        admitted_run_id: UUID.dump!(reconcile_run.run_id)
      ]
    )

    assert {:ok, reconciled, :accepted} =
             Gdd.reconcile_intent(reconcile_intent.id, instance.id, "succeeded", %{
               "passed" => true,
               "verified_head_oid" => @subject
             })

    assert reconciled.state == "succeeded"
  end

  test "Snapshot Relay new reservations are blocked during drain while reconcile and completion of pre-reserved transfers stay available" do
    alice = user()
    bob = user()
    project_id = project()
    {inst_a, _token_a} = instance(alice)
    {inst_b, _token_b} = instance(bob)
    wt_a = worktree(inst_a)
    wt_b = worktree(inst_b)
    task_a = task(project_id, alice, %{host_instance_id: inst_a.id, worktree_id: wt_a})
    _room_a = workroom(project_id, %{task_id: task_a, max_agent_hops: 3})

    wt_a2 = worktree(inst_a)
    wt_b2 = worktree(inst_b)
    task_a2 = task(project_id, alice, %{host_instance_id: inst_a.id, worktree_id: wt_a2})
    _room_a2 = workroom(project_id, %{task_id: task_a2, max_agent_hops: 3})

    oid = String.duplicate("1", 40)
    sha = String.duplicate("2", 64)

    stage_and_consent = fn task_id ->
      {:ok, staged} =
        SnapshotRelay.stage_candidate(task_id, instance_credential(inst_a), %{
          candidate_oid: oid,
          file_manifest_sha256: sha,
          target_instance_id: inst_b.id
        })

      {:ok, _} =
        SnapshotRelay.consent(staged["transfer_id"], user_credential(alice), %{
          candidate_oid: oid,
          file_manifest_sha256: sha,
          target_instance_id: inst_b.id
        })

      staged["transfer_id"]
    end

    pending_id = stage_and_consent.(task_a)
    complete_id = stage_and_consent.(task_a)
    rollback_id = stage_and_consent.(task_a2)

    assert {:ok, %{"state" => "reserved"}} =
             SnapshotRelay.reserve_transfer(complete_id, instance_credential(inst_b), %{
               target_worktree_id: wt_b
             })

    assert {:ok, %{"state" => "reserved"}} =
             SnapshotRelay.reserve_transfer(rollback_id, instance_credential(inst_b), %{
               target_worktree_id: wt_b2
             })

    assert {:ok, %{"drain_id" => _}} = Cutover.enter_drain(user_credential(alice))

    assert {:error, :cutover_drain_active} =
             SnapshotRelay.reserve_transfer(pending_id, instance_credential(inst_b), %{
               target_worktree_id: wt_b
             })

    assert {:ok, %{"state" => "consented"}} =
             SnapshotRelay.get_transfer(pending_id, instance_credential(inst_b))

    assert {:ok, %{state: "transferred"}} =
             SnapshotRelay.complete_transfer(complete_id, instance_credential(inst_b), %{
               verified_candidate_oid: oid,
               verified_manifest_sha256: sha,
               target_worktree_id: wt_b
             })

    assert {:ok, %{"state" => "rolling_back"}} =
             SnapshotRelay.reconcile_transfer(rollback_id, instance_credential(inst_b), %{})

    assert {:ok, %{"state" => "aborted"}} =
             SnapshotRelay.reconcile_transfer(rollback_id, instance_credential(inst_b), %{
               rollback_completed: true
             })
  end

  test "pre-drain implement/simplify writer settlement succeeds during drain while fresh external stages stay blocked" do
    alice = user()
    project_id = project()
    {instance, instance_token} = instance(alice)
    bundle_id = bundle_revision()

    task_id =
      task(project_id, alice, %{
        execution_mode: "gdd",
        mode_generation: 1,
        title: "Cutover GDD writer settlement",
        host_instance_id: instance.id
      })

    Repo.update_all(
      from(t in "tasks", where: t.id == type(^task_id, :binary_id)),
      set: [check_policy_sha256: @policy, active_bundle_revision_id: UUID.dump!(bundle_id)]
    )

    publish_task_id =
      task(project_id, alice, %{
        execution_mode: "trigger",
        mode_generation: 1,
        title: "Cutover GDD publish block",
        host_instance_id: instance.id
      })

    Repo.update_all(
      from(t in "tasks", where: t.id == type(^publish_task_id, :binary_id)),
      set: [check_policy_sha256: @policy, active_bundle_revision_id: UUID.dump!(bundle_id)]
    )

    room_id = workroom(project_id, %{task_id: task_id})
    publish_room_id = workroom(project_id, %{task_id: publish_task_id})

    base_attrs = fn task, stage ->
      %{
        task_id: task,
        mode_generation: 1,
        stage: stage,
        subject_commit_oid: @subject,
        contract_rev: 1,
        check_policy_sha256: @policy,
        bundle_revision_id: bundle_id
      }
    end

    stage_run = fn task, room, stage, kind, access_mode ->
      fx =
        run(instance, alice, room, %{
          task_id: task,
          kind: kind,
          disposition: "stage",
          access_mode: access_mode
        })

      Repo.update_all(
        from(e in "execution_requests", where: e.id == type(^fx.request_id, :binary_id)),
        set: [stage: stage]
      )

      Repo.update_all(
        from(r in "runs", where: r.id == type(^fx.run_id, :binary_id)),
        set: [subject_commit_oid: @subject, bundle_revision_id: UUID.dump!(bundle_id)]
      )

      fx
    end

    writer_runs =
      for stage <- ["implement", "simplify"] do
        run_fx = stage_run.(task_id, room_id, stage, "gdd_stage", "writer")
        {stage, run_fx}
      end

    fresh_cases =
      for {stage, kind} <- [{"review", "gdd_stage"}, {"gates", "gate_check"}] do
        run_fx = stage_run.(task_id, room_id, stage, kind, "readonly")
        {:ok, intent, :created} = Gdd.create_intent(base_attrs.(task_id, stage), instance_credential(instance))
        {stage, run_fx, intent}
      end

    publish_run = stage_run.(publish_task_id, publish_room_id, "publish", "external_effect", "readonly")

    {:ok, publish_intent, :created} =
      Gdd.create_intent(
        Map.put(base_attrs.(publish_task_id, "publish"), :destination, %{
          provider: "github",
          repository: "acme/widgets",
          source_branch: "symmetry/gdd/feature",
          target_branch: "main",
          expected_author: "symmetry-bot"
        }),
        instance_credential(instance)
      )

    fresh_cases = fresh_cases ++ [{"publish", publish_run, publish_intent}]

    assert {:ok, %{"drain_id" => _}} = Cutover.enter_drain(user_credential(alice))

    for {stage, run_fx, intent} <- fresh_cases do
      fence = %{claim_id: run_fx.claim_id, generation: run_fx.generation, runtime_epoch: 0}

      assert {:error, :cutover_drain_active} =
               Gdd.admit_intent(intent.id, instance.id, run_fx.run_id, fence: fence)

      blocked_http =
        build_conn()
        |> send_bearer(instance_token)
        |> json_post("/api/v2/gdd/intents/#{intent.id}/admit", %{
          "run_id" => run_fx.run_id,
          "claim_id" => run_fx.claim_id,
          "generation" => run_fx.generation,
          "runtime_epoch" => 0
        })

      assert blocked_http.status == 409
      assert json_body(blocked_http)["error"] == "cutover_drain_active"

      assert Repo.one!(
               from(g in "gdd_stage_intents",
                 where: g.id == type(^intent.id, :binary_id),
                 select: g.state
               )
             ) == "pending"

      assert stage in ["review", "gates", "publish"]
    end

    for {stage, run_fx} <- writer_runs do
      # Production daemon sequence: pre-drain writer run finishes after drain begins, then freezes
      # subject / creates intent, admits it, and settles the receipt during drain.
      {:ok, intent, :created} = Gdd.create_intent(base_attrs.(task_id, stage), instance_credential(instance))
      fence = %{claim_id: run_fx.claim_id, generation: run_fx.generation, runtime_epoch: 0}

      assert {:ok, admitted, :admitted} = Gdd.admit_intent(intent.id, instance.id, run_fx.run_id, fence: fence)
      assert admitted.state == "dispatch_admitted"

      receipt_resp =
        build_conn()
        |> send_bearer(instance_token)
        |> json_put("/api/v2/receipts/effects/#{admitted.action_key}", %{
          "schema_version" => "symmetry.v2.gdd_stage_receipt",
          "action_key" => admitted.action_key,
          "task_id" => task_id,
          "stage" => stage,
          "subject_commit_oid" => @subject,
          "state" => "succeeded",
          "remote_receipt" => %{
            "outcome" => "created",
            "passed" => true,
            "verified_head_oid" => @subject
          }
        })

      assert receipt_resp.status == 200
      assert json_body(receipt_resp)["outcome"] == "accepted"

      assert Repo.one!(
               from(g in "gdd_stage_intents",
                 where: g.id == type(^intent.id, :binary_id),
                 select: g.state
               )
             ) == "succeeded"
    end
  end
end
