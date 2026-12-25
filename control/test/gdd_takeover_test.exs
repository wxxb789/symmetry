defmodule SymmetryControl.Gdd.TakeoverTest do
  use SymmetryControl.ConnCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.AutomationFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.Contracts
  alias SymmetryControl.Gdd
  alias SymmetryControl.Gdd.Intents
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs
  alias SymmetryControl.Settings
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Driver
  alias SymmetryControl.Workrooms.Switches
  alias SymmetryControl.Worktrees
  alias SymmetryControl.Worktrees.WriterLock

  @subject "0123456789abcdef0123456789abcdef01234567"
  @policy :binary.copy(<<9>>, 32)

  setup do
    alice = user(%{"email" => "alice@example.com"})
    bob = user(%{"email" => "bob@example.com"})
    {_bob_session, bob_token} = session_token(bob)
    project = project()
    {instance, instance_token} = instance(alice)
    task = task(project, alice, %{execution_mode: "gdd", mode_generation: 1})
    wt = worktree(instance, %{local_worktree_id: "wt-gdd-1"})
    bundle_id = bundle_revision()

    Repo.update_all(
      from(t in "tasks", where: t.id == type(^task, :binary_id)),
      set: [
        check_policy_sha256: @policy,
        active_bundle_revision_id: Ecto.UUID.dump!(bundle_id),
        worktree_id: Ecto.UUID.dump!(wt),
        host_instance_id: Ecto.UUID.dump!(instance.id)
      ]
    )

    room = workroom(project, %{task_id: task})

    %{
      alice: alice,
      bob: bob,
      bob_token: bob_token,
      instance: instance,
      instance_token: instance_token,
      project: project,
      task: task,
      worktree_id: wt,
      room: room,
      bundle_id: bundle_id
    }
  end

  test "takeover supersedes pending intents, fences admitted/running, tracks pausing until stop-proof, and preserves fenced_effects on exact replay",
       ctx do
    pending = create!(ctx, "review")
    admitted = create!(ctx, "gates")
    running = create!(ctx, "simplify")

    gates_run = stage_run(ctx, "gate_check", "gates", "readonly", @subject)
    simplify_run = stage_run(ctx, "gdd_stage", "simplify", "writer", @subject)
    claim(ctx.instance, ctx.worktree_id, simplify_run)

    {:ok, _intent, :admitted} =
      Intents.admit(admitted.id, ctx.instance.id, gates_run.run_id,
        fence: %{claim_id: gates_run.claim_id, generation: gates_run.generation, runtime_epoch: 0}
      )

    {:ok, _intent, :admitted} =
      Intents.admit(running.id, ctx.instance.id, simplify_run.run_id,
        fence: %{claim_id: simplify_run.claim_id, generation: simplify_run.generation, runtime_epoch: 0}
      )

    # Mark running via intent state before takeover to test both admitted & running transitions.
    Repo.update_all(
      from(g in "gdd_stage_intents", where: g.id == type(^running.id, :binary_id)),
      set: [state: "running"]
    )

    cmd_id = "cmd-takeover-#{System.unique_integer([:positive])}"

    assert {:ok, receipt} =
             Driver.pause_take_over(ctx.task, user_credential(ctx.bob), %{
               expected_driver_revision: 1,
               expected_mode_generation: 1,
               client_command_id: cmd_id
             })

    assert receipt.mode_generation == 2
    assert receipt.pausing == true
    assert length(receipt.fenced_effects) == 3

    # P3-01: Exact replay of the same client_command_id returns the IDENTICAL fenced_effects!
    assert {:ok, replayed} =
             Driver.pause_take_over(ctx.task, user_credential(ctx.bob), %{
               expected_driver_revision: 1,
               expected_mode_generation: 1,
               client_command_id: cmd_id
             })

    assert replayed.replayed == true
    assert replayed.fenced_effects == receipt.fenced_effects
    assert replayed.pausing == true

    states = Map.new(Intents.for_task(ctx.task), &{&1.id, &1.state})
    assert states[pending.id] == "superseded"
    assert states[admitted.id] == "potentially_issued"
    assert states[running.id] == "unknown_needs_readback"

    # Resume MUST fail with :unproven_stop while writer run is still stopping!
    assert {:error, :unproven_stop} =
             Gdd.resume_gdd(ctx.task, user_credential(ctx.bob), %{
               expected_driver_revision: 2,
               expected_mode_generation: 2
             })

    # P1-01: Settling terminal run status ALONE MUST NOT clear the pausing stop-proof barrier!
    assert {:ok, {:accepted, _}} =
             Runs.settle_terminal(
               simplify_run.run_id,
               "term-stop-1",
               %{
                 "schema_version" => "symmetry.v2.terminal_transition",
                 "run_id" => simplify_run.run_id,
                 "transition_id" => "term-stop-1",
                 "claim_id" => simplify_run.claim_id,
                 "generation" => 1,
                 "runtime_epoch" => 0,
                 "state" => "stopped",
                 "outcome" => %{"exit_code" => 0}
               },
               Credential.instance(ctx.instance, ctx.alice)
             )

    # Still blocked by :unproven_stop until physical worktree release with stop-proof lands!
    assert {:error, :unproven_stop} =
             Gdd.resume_gdd(ctx.task, user_credential(ctx.bob), %{
               expected_driver_revision: 2,
               expected_mode_generation: 2
             })

    # Physical worktree release WITH stop-proof clears the pausing barrier!
    assert {:ok, %{outcome: "released"}} =
             Worktrees.release(
               %{
                 "local_worktree_id" => "wt-gdd-1",
                 "owner_run_id" => simplify_run.run_id,
                 "owner_session_id" => "session-" <> simplify_run.run_id,
                 "claim_id" => simplify_run.claim_id,
                 "generation" => 1,
                 "runtime_epoch" => 0,
                 "launch_id" => "launch-" <> simplify_run.run_id,
                 "stop_proof" => %{
                   "wait_stopped" => true,
                   "os_mechanism" => "windows_job_object",
                   "launch_id" => "launch-" <> simplify_run.run_id,
                   "receipt_id" => "rcpt-" <> simplify_run.run_id
                 }
               },
               Credential.instance(ctx.instance, ctx.alice)
             )

    # Now pausing barrier is cleared via durable stop-proof, but unresolved fenced intents still block resume!
    assert {:error, :unresolved_intents} =
             Gdd.resume_gdd(ctx.task, user_credential(ctx.bob), %{
               expected_driver_revision: 2,
               expected_mode_generation: 2
             })

    # Reconciliation requires exact observed OID + proof (not bare boolean or empty map)!
    assert {:error, :invalid_receipt} =
             Gdd.reconcile_intent(running.id, ctx.instance.id, "already_issued", %{})

    assert {:error, :unverified_readback} =
             Gdd.reconcile_intent(running.id, ctx.instance.id, "already_issued", %{"verified_head_oid" => true})

    proof = %{"passed" => true, "outcome" => "passed", "verified_head_oid" => @subject}

    assert {:ok, _intent, :accepted} =
             Gdd.reconcile_intent(running.id, ctx.instance.id, "already_issued", proof)

    assert {:ok, _intent, :accepted} =
             Gdd.reconcile_intent(admitted.id, ctx.instance.id, "already_issued", proof)

    # P2-05 & P1-01: HTTP Resume GDD WITHOUT optional `base_branch` defaults to `"main"`
    # and transactionally enqueues the first durable stage execution request (`implement`)!
    resp =
      build_conn()
      |> send_bearer(ctx.bob_token)
      |> put_req_header("origin", "http://localhost:4000")
      |> put_req_header("x-symmetry-csrf", Token.csrf_token(ctx.bob_token))
      |> json_post("/api/v2/tasks/#{ctx.task}/gdd", %{
        "schema_version" => "symmetry.v2.gdd_control_action",
        "action" => "resume_gdd",
        "expected_driver_revision" => 2,
        "expected_mode_generation" => 2
      })

    assert resp.status == 200
    body = json_body(resp)
    assert body["mode_generation"] == 3
    assert body["base_branch"] == "main"
    assert body["first_stage"] == "implement"
    assert is_binary(body["check_policy_sha256"]) and byte_size(body["check_policy_sha256"]) == 64
    assert is_binary(body["execution_request_id"])

    # Real daemon production admission claims the enqueued durable stage request!
    admit_resp =
      build_conn()
      |> send_bearer(ctx.instance_token)
      |> json_post("/api/v2/workrooms/#{ctx.room}/admit", %{
        "request_id" => body["execution_request_id"]
      })

    assert admit_resp.status == 200
    admitted_run = json_body(admit_resp)
    assert admitted_run["kind"] == "gdd_stage"
    assert admitted_run["stage"] == "implement"
    assert admitted_run["execution_request_id"] == body["execution_request_id"]

    # P2-01: Freeze the subject, create and admit the intent via HTTP, and verify schema parity.
    freeze_resp =
      build_conn()
      |> send_bearer(ctx.instance_token)
      |> json_post("/api/v2/gdd/runs/#{admitted_run["run_id"]}/freeze-subject", %{
        "claim_id" => admitted_run["claim_id"],
        "generation" => admitted_run["generation"],
        "runtime_epoch" => admitted_run["runtime_epoch"],
        "subject_commit_oid" => @subject
      })

    assert freeze_resp.status == 200

    create_intent_resp =
      build_conn()
      |> send_bearer(ctx.instance_token)
      |> json_post("/api/v2/gdd/intents", %{
        "schema_version" => "symmetry.v2.gdd_intent_create",
        "task_id" => ctx.task,
        "mode_generation" => 3,
        "stage" => "implement",
        "subject_commit_oid" => @subject,
        "contract_rev" => 1,
        "check_policy_sha256" => body["check_policy_sha256"],
        "bundle_revision_id" => body["bundle_revision_id"]
      })

    assert create_intent_resp.status == 201
    created_intent = json_body(create_intent_resp)
    assert :ok = Contracts.validate("gdd-stage-intent", created_intent, Settings.contracts_dir())

    admit_intent_resp =
      build_conn()
      |> send_bearer(ctx.instance_token)
      |> json_post("/api/v2/gdd/intents/#{created_intent["id"]}/admit", %{
        "schema_version" => "symmetry.v2.gdd_intent_admit",
        "claim_id" => admitted_run["claim_id"],
        "generation" => admitted_run["generation"],
        "runtime_epoch" => admitted_run["runtime_epoch"],
        "run_id" => admitted_run["run_id"]
      })

    assert admit_intent_resp.status == 200
    assert :ok = Contracts.validate("gdd-stage-intent", json_body(admit_intent_resp), Settings.contracts_dir())
  end

  test "P0-1: a same-team non-host instance without an agent run cannot create intents over HTTP", ctx do
    {idle, idle_token} = instance(ctx.alice)

    assert idle.id != ctx.instance.id

    response =
      build_conn()
      |> send_bearer(idle_token)
      |> json_post("/api/v2/gdd/intents", %{
        "schema_version" => "symmetry.v2.gdd_intent_create",
        "task_id" => ctx.task,
        "mode_generation" => 1,
        "stage" => "review",
        "subject_commit_oid" => @subject,
        "contract_rev" => 1,
        "check_policy_sha256" => Base.encode16(@policy, case: :lower),
        "bundle_revision_id" => ctx.bundle_id
      })

    assert response.status == 403
    assert json_body(response)["error"] == "unauthorized"
  end

  test "P1-02 & P1-01: resume_gdd fails closed with :missing_bundle when team has no bundle, and propagates custom base_branch across successor stages",
       ctx do
    # Remove all team bundle revisions and task active_bundle_revision_id -> MUST fail with :missing_bundle!
    no_bundle_task =
      task(ctx.project, ctx.alice, %{
        execution_mode: "interactive",
        mode_generation: 1,
        host_instance_id: ctx.instance.id,
        worktree_id: ctx.worktree_id
      })

    _no_bundle_room = workroom(ctx.project, %{task_id: no_bundle_task})

    Repo.update_all(
      from(t in "tasks", where: t.id == type(^ctx.task, :binary_id)),
      set: [active_bundle_revision_id: nil]
    )

    Repo.delete_all("harness_bundle_revisions")

    assert {:error, :missing_bundle} =
             Gdd.resume_gdd(no_bundle_task, user_credential(ctx.alice), %{
               expected_driver_revision: 1,
               expected_mode_generation: 1
             })

    # Publish a fresh bundle and resume with custom base_branch "release/2026" -> successor stage inherits it!
    fresh_bundle = bundle_revision()

    assert {:ok, resumed} =
             Gdd.resume_gdd(no_bundle_task, user_credential(ctx.alice), %{
               expected_driver_revision: 1,
               expected_mode_generation: 1,
               base_branch: "release/2026"
             })

    assert resumed.base_branch == "release/2026"
    assert resumed.bundle_revision_id == fresh_bundle

    # Claim implement request, settle implement intent -> successor `simplify` request carries `release/2026`!
    no_bundle_room_id =
      from(w in "workrooms", where: w.task_id == type(^no_bundle_task, :binary_id), select: w.id)
      |> Repo.one!()
      |> Ecto.UUID.load!()

    {:ok, impl_admitted} =
      Admission.admit_next(no_bundle_room_id, Credential.instance(ctx.instance, ctx.alice), %{
        request_id: resumed.execution_request_id
      })

    assert {:ok, _} =
             Gdd.freeze_run_subject(impl_admitted["run_id"], ctx.instance.id, @subject, %{
               claim_id: impl_admitted["claim_id"],
               generation: impl_admitted["generation"],
               runtime_epoch: impl_admitted["runtime_epoch"]
             })

    {:ok, impl_intent, :created} =
      Gdd.create_intent(
        %{
          task_id: no_bundle_task,
          mode_generation: resumed.mode_generation,
          stage: "implement",
          subject_commit_oid: @subject,
          contract_rev: resumed.contract_rev,
          check_policy_sha256: resumed.check_policy_sha256,
          bundle_revision_id: fresh_bundle
        },
        Credential.instance(ctx.instance, ctx.alice)
      )

    {:ok, _, :admitted} =
      Gdd.admit_intent(impl_intent.id, ctx.instance.id, impl_admitted["run_id"],
        fence: %{
          claim_id: impl_admitted["claim_id"],
          generation: impl_admitted["generation"],
          runtime_epoch: impl_admitted["runtime_epoch"]
        }
      )

    {:ok, _, :accepted} =
      record_intent_receipt(impl_intent.id, ctx.instance.id, "succeeded", %{
        "passed" => true,
        "verified_head_oid" => @subject
      })

    next_seed =
      Repo.one!(
        from(e in "execution_requests",
          where: e.task_id == type(^no_bundle_task, :binary_id) and e.stage == "simplify",
          select: e.seed_payload
        )
      )

    assert next_seed["base_branch"] == "release/2026"
    assert next_seed["bundle_revision_id"] == fresh_bundle
  end

  test "HTTP resume_gdd rejects invalid branch ref format", ctx do
    {:ok, _} =
      Driver.pause_take_over(ctx.task, user_credential(ctx.bob), %{
        expected_driver_revision: 1,
        expected_mode_generation: 1
      })

    bad =
      build_conn()
      |> send_bearer(ctx.bob_token)
      |> put_req_header("origin", "http://localhost:4000")
      |> put_req_header("x-symmetry-csrf", Token.csrf_token(ctx.bob_token))
      |> json_post("/api/v2/tasks/#{ctx.task}/gdd", %{
        "schema_version" => "symmetry.v2.gdd_control_action",
        "action" => "resume_gdd",
        "expected_driver_revision" => 2,
        "expected_mode_generation" => 2,
        "base_branch" => "../escape"
      })

    assert bad.status == 422
    assert json_body(bad)["error"] == "invalid_branch"
  end

  test "P1-01: Control decodes exact daemon terminal-transition & worktree-release payloads and propagates Azure org/project & consented_paths across successors",
       ctx do
    # 1. Exact daemon `gddTerminalBody` (no forbidden run_id) and `releaseBody`
    #    (`symmetry.v2.worktree_release`, no forbidden instance_id) MUST decode via Contracts.decode/3!
    term_json =
      Jason.encode!(%{
        "schema_version" => "symmetry.v2.terminal_transition",
        "generation" => 1,
        "claim_id" => Ecto.UUID.generate(),
        "transition_id" => "gdd-term-launch-12345678",
        "state" => "succeeded",
        "runtime_epoch" => 0,
        "outcome" => %{"exit_code" => 0}
      })

    rel_json =
      Jason.encode!(%{
        "schema_version" => "symmetry.v2.worktree_release",
        "local_worktree_id" => String.duplicate("b", 64),
        "owner_run_id" => Ecto.UUID.generate(),
        "owner_session_id" => "sess-mode2",
        "claim_id" => Ecto.UUID.generate(),
        "generation" => 1,
        "runtime_epoch" => 0,
        "launch_id" => "launch-abc",
        "stop_proof" => %{
          "wait_stopped" => true,
          "os_mechanism" => "windows_job_object",
          "launch_id" => "launch-abc",
          "receipt_id" => "rcpt-abc"
        }
      })

    assert {:ok, _} = Contracts.decode(:terminal_transition, term_json, Settings.contracts_dir())
    assert {:ok, _} = Contracts.decode(:worktree_release, rel_json, Settings.contracts_dir())

    # 2. Azure repository coordinates (`organization`, `project`) AND `consented_paths` propagate
    #    from `resume_gdd` into implement AND across successor stages!
    ado_proj = project()

    ado_repo =
      repository(ado_proj, %{
        provider: "azure_devops",
        full_name: "acme-org/core-proj/widgets",
        external_id: "ado-repo-99"
      })

    {:ok, _} =
      "automation_triggers"
      |> Repo.insert_all([
        %{
          id: Ecto.UUID.dump!(Ecto.UUID.generate()),
          repository_id: Ecto.UUID.dump!(ado_repo),
          provider: "azure_devops",
          subscription_id: "ado-coord-sub-#{System.unique_integer([:positive])}",
          organization: "acme-org",
          project_name: "core-proj",
          secret_ciphertext: <<1, 2, 3>>,
          secret_sha256: :crypto.hash(:sha256, "s"),
          trigger_policy_rev: 1,
          enabled: true,
          inserted_at: DateTime.utc_now(),
          updated_at: DateTime.utc_now()
        }
      ])
      |> then(fn {1, _} -> {:ok, :ok} end)

    ado_task =
      task(ado_proj, ctx.bob, %{
        execution_mode: "interactive",
        mode_generation: 0,
        host_instance_id: ctx.instance.id,
        worktree_id: ctx.worktree_id
      })

    ado_room = workroom(ado_proj, %{task_id: ado_task})

    Repo.update_all(
      from(t in "tasks", where: t.id == type(^ado_task, :binary_id)),
      set: [active_bundle_revision_id: Ecto.UUID.dump!(ctx.bundle_id)]
    )

    assert {:ok, resumed} =
             Gdd.resume_gdd(ado_task, user_credential(ctx.bob), %{
               expected_driver_revision: 1,
               expected_mode_generation: 0,
               base_branch: "main",
               consented_paths: ["src/deliverable.ex"]
             })

    impl_seed =
      Repo.one!(
        from(e in "execution_requests",
          where: e.id == type(^resumed.execution_request_id, :binary_id),
          select: e.seed_payload
        )
      )

    assert impl_seed["provider"] == "azure_devops"
    assert impl_seed["organization"] == "acme-org"
    assert impl_seed["project"] == "core-proj"
    assert impl_seed["repository_id"] == "ado-repo-99"
    assert impl_seed["consented_paths"] == ["src/deliverable.ex"]

    # Settle implement -> verify simplify successor ALSO carries Azure org/project & consented_paths!
    impl_run =
      run(ctx.instance, ctx.alice, ado_room, %{
        task_id: ado_task,
        kind: "gdd_stage",
        disposition: "stage",
        access_mode: "writer"
      })

    Repo.update_all(
      from(e in "execution_requests", where: e.id == type(^impl_run.request_id, :binary_id)),
      set: [stage: "implement"]
    )

    Repo.update_all(
      from(r in "runs", where: r.id == type(^impl_run.run_id, :binary_id)),
      set: [subject_commit_oid: @subject, bundle_revision_id: Ecto.UUID.dump!(ctx.bundle_id)]
    )

    {:ok, impl_intent, :created} =
      Gdd.create_intent(
        %{
          task_id: ado_task,
          mode_generation: resumed.mode_generation,
          stage: "implement",
          subject_commit_oid: @subject,
          contract_rev: resumed.contract_rev,
          check_policy_sha256: resumed.check_policy_sha256,
          bundle_revision_id: ctx.bundle_id
        },
        Credential.instance(ctx.instance, ctx.alice)
      )

    {:ok, _, :admitted} =
      Gdd.admit_intent(impl_intent.id, ctx.instance.id, impl_run.run_id,
        fence: %{claim_id: impl_run.claim_id, generation: impl_run.generation, runtime_epoch: 0}
      )

    {:ok, _, :accepted} =
      record_intent_receipt(impl_intent.id, ctx.instance.id, "succeeded", %{
        "passed" => true,
        "verified_head_oid" => @subject
      })

    simp_seed =
      Repo.one!(
        from(e in "execution_requests",
          where: e.task_id == type(^ado_task, :binary_id) and e.stage == "simplify",
          select: e.seed_payload
        )
      )

    assert simp_seed["organization"] == "acme-org"
    assert simp_seed["project"] == "core-proj"
    assert simp_seed["consented_paths"] == ["src/deliverable.ex"]
  end

  test "release-before-pause clears pause marker at authoritative claim seam, still blocks resume while active, and resumes after terminal settlement",
       ctx do
    writer = stage_run(ctx, "gdd_stage", "simplify", "writer", @subject)
    claim(ctx.instance, ctx.worktree_id, writer)

    # Writer releases its physical claim with verified OS stop proof while the run row is still active.
    assert {:ok, %{outcome: "released"}} =
             Worktrees.release(
               %{
                 "local_worktree_id" => "wt-gdd-1",
                 "owner_run_id" => writer.run_id,
                 "owner_session_id" => "session-" <> writer.run_id,
                 "claim_id" => writer.claim_id,
                 "generation" => 1,
                 "runtime_epoch" => 0,
                 "launch_id" => "launch-" <> writer.run_id,
                 "stop_proof" => %{
                   "wait_stopped" => true,
                   "os_mechanism" => "windows_job_object",
                   "launch_id" => "launch-" <> writer.run_id,
                   "receipt_id" => "rcpt-" <> writer.run_id
                 }
               },
               Credential.instance(ctx.instance, ctx.alice)
             )

    # Driver pauses before terminal settlement arrives: authoritative claim already proves stop.
    assert {:ok, pause_rcpt} =
             Driver.pause_take_over(ctx.task, user_credential(ctx.bob), %{
               expected_driver_revision: 1,
               expected_mode_generation: 1
             })

    assert pause_rcpt.pausing == false

    assert Repo.one!(
             from(t in "tasks", where: t.id == type(^ctx.task, :binary_id), select: t.pausing_until_stop_of_run_id)
           ) == nil

    # Resume MUST still block while the writer run row is active/stopping.
    assert {:error, :unproven_stop} =
             Gdd.resume_gdd(ctx.task, user_credential(ctx.bob), %{
               expected_driver_revision: 2,
               expected_mode_generation: 2
             })

    # Once terminal settlement lands, resume succeeds because physical stop was already verified.
    assert {:ok, {:accepted, _}} =
             Runs.settle_terminal(
               writer.run_id,
               "term-release-before-pause-1",
               %{
                 "schema_version" => "symmetry.v2.terminal_transition",
                 "run_id" => writer.run_id,
                 "transition_id" => "term-release-before-pause-1",
                 "claim_id" => writer.claim_id,
                 "generation" => 1,
                 "runtime_epoch" => 0,
                 "state" => "stopped",
                 "outcome" => %{"exit_code" => 0}
               },
               Credential.instance(ctx.instance, ctx.alice)
             )

    assert {:ok, resumed} =
             Gdd.resume_gdd(ctx.task, user_credential(ctx.bob), %{
               expected_driver_revision: 2,
               expected_mode_generation: 2
             })

    assert resumed.mode_generation == 3
    assert is_binary(resumed.execution_request_id)
  end

  test "fenced or unreleased writer keeps pause barrier across terminal settlement until verified stop clears it",
       ctx do
    writer = stage_run(ctx, "gdd_stage", "simplify", "writer", @subject)
    claim(ctx.instance, ctx.worktree_id, writer)

    # Simulate a stop-fenced claim (owner_run_id cleared, fenced_until_stop_of_run_id still set).
    Repo.update_all(
      from(c in "worktree_claims",
        where: c.instance_id == type(^ctx.instance.id, :binary_id) and c.worktree_id == type(^ctx.worktree_id, :binary_id)
      ),
      set: [owner_run_id: nil, fenced_until_stop_of_run_id: Ecto.UUID.dump!(writer.run_id)]
    )

    assert {:ok, pause_rcpt} =
             Driver.pause_take_over(ctx.task, user_credential(ctx.bob), %{
               expected_driver_revision: 1,
               expected_mode_generation: 1
             })

    assert pause_rcpt.pausing == true

    assert Repo.one!(
             from(t in "tasks", where: t.id == type(^ctx.task, :binary_id), select: t.pausing_until_stop_of_run_id)
           ) == Ecto.UUID.dump!(writer.run_id)

    # Terminal settlement alone MUST NOT clear the unproven physical stop barrier.
    assert {:ok, {:accepted, _}} =
             Runs.settle_terminal(
               writer.run_id,
               "term-fenced-1",
               %{
                 "schema_version" => "symmetry.v2.terminal_transition",
                 "run_id" => writer.run_id,
                 "transition_id" => "term-fenced-1",
                 "claim_id" => writer.claim_id,
                 "generation" => 1,
                 "runtime_epoch" => 0,
                 "state" => "stopped",
                 "outcome" => %{"exit_code" => 0}
               },
               Credential.instance(ctx.instance, ctx.alice)
             )

    assert {:error, :unproven_stop} =
             Gdd.resume_gdd(ctx.task, user_credential(ctx.bob), %{
               expected_driver_revision: 2,
               expected_mode_generation: 2
             })

    # Verified OS stop release clears both the fenced claim and the pausing barrier.
    assert {:ok, %{outcome: "released"}} =
             Worktrees.release(
               %{
                 "local_worktree_id" => "wt-gdd-1",
                 "owner_run_id" => writer.run_id,
                 "owner_session_id" => "session-" <> writer.run_id,
                 "claim_id" => writer.claim_id,
                 "generation" => 1,
                 "runtime_epoch" => 0,
                 "launch_id" => "launch-" <> writer.run_id,
                 "stop_proof" => %{
                   "wait_stopped" => true,
                   "os_mechanism" => "windows_job_object",
                   "launch_id" => "launch-" <> writer.run_id,
                   "receipt_id" => "rcpt-" <> writer.run_id
                 }
               },
               Credential.instance(ctx.instance, ctx.alice)
             )

    assert {:ok, resumed} =
             Gdd.resume_gdd(ctx.task, user_credential(ctx.bob), %{
               expected_driver_revision: 2,
               expected_mode_generation: 2
             })

    assert resumed.mode_generation == 3
  end

  test "pause during switch stop_proven window does not strand pausing barrier", ctx do
    writer = stage_run(ctx, "gdd_stage", "implement", "writer", @subject)
    claim(ctx.instance, ctx.worktree_id, writer)

    assert {:ok, initiated} =
             Switches.initiate(ctx.task, user_credential(ctx.alice), %{
               from_run_id: writer.run_id,
               to_agent_profile: "claude_code",
               expected_driver_revision: 1
             })

    stop_proof = %{
      "wait_stopped" => true,
      "os_mechanism" => "windows_job_object",
      "launch_id" => "launch-" <> writer.run_id,
      "receipt_id" => "rcpt-" <> writer.run_id,
      "owner_session_id" => "session-" <> writer.run_id,
      "claim_id" => writer.claim_id,
      "generation" => 1,
      "runtime_epoch" => 0
    }

    assert {:ok, {:accepted, _}} =
             Runs.record_stop_proof(
               initiated.switch_id,
               %{
                 "schema_version" => "symmetry.v2.switch_receipt",
                 "switch_id" => initiated.switch_id,
                 "worktree_id" => ctx.worktree_id,
                 "from_run_id" => writer.run_id,
                 "stop_proof" => stop_proof,
                 "fidelity" => %{"converted" => false, "installed" => false, "loaded" => false, "losses" => []}
               },
               Credential.instance(ctx.instance, ctx.alice)
             )

    # Pause in the stop_proven window (after record_stop_proof, before switch completion).
    assert {:ok, pause_rcpt} =
             Driver.pause_take_over(ctx.task, user_credential(ctx.bob), %{
               expected_driver_revision: 1,
               expected_mode_generation: 1
             })

    refute pause_rcpt.pausing

    assert Repo.one!(
             from(t in "tasks", where: t.id == type(^ctx.task, :binary_id), select: t.pausing_until_stop_of_run_id)
           ) == nil

    assert {:ok, _} =
             Switches.complete(
               initiated.switch_id,
               Credential.instance(ctx.instance, ctx.alice),
               %{
                 "schema_version" => "symmetry.v2.switch_completion",
                 "switch_id" => initiated.switch_id,
                 "worktree_id" => ctx.worktree_id,
                 "from_run_id" => writer.run_id,
                 "outcome" => "completed",
                 "stop_proof" => stop_proof,
                 "fidelity" => %{
                   "converted" => false,
                   "installed" => false,
                   "loaded" => false,
                   "resumed" => nil,
                   "seeded_target_session_id" => "seed-stop-proven",
                   "losses" => %{
                     "encrypted_thinking_stripped" => 0,
                     "role_flattened" => 0,
                     "aborted_partial_tool" => 0,
                     "truncated_tool_output" => 0,
                     "fallback_constructed_context" => 1
                   }
                 }
               }
             )

    assert {:ok, {:accepted, _}} =
             Runs.settle_terminal(
               writer.run_id,
               Ecto.UUID.generate(),
               %{
                 "claim_id" => writer.claim_id,
                 "generation" => 1,
                 "runtime_epoch" => 0,
                 "state" => "stopped",
                 "outcome" => %{"exit_code" => 0}
               },
               Credential.instance(ctx.instance, ctx.alice)
             )

    assert {:ok, resumed} =
             Gdd.resume_gdd(ctx.task, user_credential(ctx.bob), %{
               expected_driver_revision: 2,
               expected_mode_generation: 2
             })

    assert resumed.mode_generation == 3
  end

  test "P-B: new unbound writer requests are refused with binding_required instead of pinning a 0039 pause target", ctx do
    no_wt_task = task(ctx.project, ctx.alice, %{execution_mode: "gdd", mode_generation: 1})

    no_wt_room = workroom(ctx.project, %{task_id: no_wt_task})

    # Prevention on new Tasks: the unbound writer request is refused with `binding_required`
    # and creates no run or claim for a later pause to target.
    request_id =
      Admission.insert_request!(%{
        workroom_id: no_wt_room,
        task_id: no_wt_task,
        kind: "gdd_stage",
        stage: "implement",
        disposition: "stage",
        access_mode: "writer",
        target_agent_profile: "codex",
        cause_event_seq: System.unique_integer([:positive]),
        epoch_id: 0
      })

    assert {:error, :binding_required} =
             Admission.admit_next(no_wt_room, Credential.instance(ctx.instance, ctx.alice), %{
               request_id: request_id
             })

    assert Repo.one!(
             from(e in "execution_requests",
               where: e.id == type(^request_id, :binary_id),
               select: e.state
             )
           ) == "pending"

    refute Repo.exists?(
             from(r in "runs",
               join: e in "execution_requests",
               on: e.id == r.execution_request_id,
               where: e.task_id == type(^no_wt_task, :binary_id)
             )
           )
  end

  test "P-B historical: terminal settlement is not Stop for an existing unbound pause", ctx do
    no_wt_task = task(ctx.project, ctx.alice, %{execution_mode: "gdd", mode_generation: 1})

    Repo.update_all(
      from(t in "tasks", where: t.id == type(^no_wt_task, :binary_id)),
      set: [check_policy_sha256: @policy, active_bundle_revision_id: Ecto.UUID.dump!(ctx.bundle_id)]
    )

    no_wt_room = workroom(ctx.project, %{task_id: no_wt_task})

    # Historical fail-closed check retained: a pre-cutover unbound writer pause is not
    # satisfied by terminal settlement and keeps blocking resume.
    writer =
      run(ctx.instance, ctx.alice, no_wt_room, %{
        task_id: no_wt_task,
        kind: "gdd_stage",
        disposition: "stage",
        access_mode: "writer"
      })

    assert {:ok, %{pausing: true}} =
             Driver.pause_take_over(no_wt_task, user_credential(ctx.bob), %{
               expected_driver_revision: 1,
               expected_mode_generation: 1
             })

    assert Repo.one!(
             from(t in "tasks",
               where: t.id == type(^no_wt_task, :binary_id),
               select: {t.pausing_until_stop_of_run_id, t.pausing_until_stop_of_launch_id}
             )
           ) == {Ecto.UUID.dump!(writer.run_id), nil}

    assert {:ok, {:accepted, _}} =
             Runs.settle_terminal(
               writer.run_id,
               Ecto.UUID.generate(),
               %{
                 "claim_id" => writer.claim_id,
                 "generation" => 1,
                 "runtime_epoch" => 0,
                 "state" => "stopped",
                 "outcome" => %{"exit_code" => 0}
               },
               Credential.instance(ctx.instance, ctx.alice)
             )

    refute Repo.exists?(from(s in "run_stops", where: s.run_id == type(^writer.run_id, :binary_id)))

    assert Repo.one!(
             from(t in "tasks",
               where: t.id == type(^no_wt_task, :binary_id),
               select: {t.pausing_until_stop_of_run_id, t.pausing_until_stop_of_launch_id}
             )
           ) == {Ecto.UUID.dump!(writer.run_id), nil}

    assert {:error, :unproven_stop} =
             Gdd.resume_gdd(no_wt_task, user_credential(ctx.bob), %{
               expected_driver_revision: 2,
               expected_mode_generation: 2
             })
  end

  test "a stopped launch never satisfies a pause bound to its same-run replacement", ctx do
    writer = stage_run(ctx, "gdd_stage", "simplify", "writer", @subject)
    claim(ctx.instance, ctx.worktree_id, writer)
    credential = Credential.instance(ctx.instance, ctx.alice)
    fence_a = WriterLock.fetch(ctx.instance.id, ctx.worktree_id).owner_fence
    proof = %{"wait_stopped" => true, "os_mechanism" => "windows_job_object"}
    attrs = fn fence -> Map.merge(fence, %{"run_id" => writer.run_id, "stop_proof" => proof}) end
    release = fn fence -> WriterLock.release!(ctx.worktree_id, credential, attrs.(fence)) end

    assert {:ok, %{replayed: false}} = release.(fence_a)
    assert {:error, :ownership_lost} = WriterLock.acquire!(ctx.worktree_id, credential, attrs.(fence_a))

    fence_b = %{fence_a | "launch_id" => "same-run-launch-b", "receipt_id" => "same-run-receipt-b"}
    assert {:ok, %{acquired: true}} = WriterLock.acquire!(ctx.worktree_id, credential, attrs.(fence_b))

    assert {:ok, %{pausing: true}} =
             Driver.pause_take_over(ctx.task, user_credential(ctx.bob), %{
               expected_driver_revision: 1,
               expected_mode_generation: 1
             })

    read_target = fn ->
      Repo.one!(
        from(t in "tasks",
          where: t.id == type(^ctx.task, :binary_id),
          select: {t.pausing_until_stop_of_run_id, t.pausing_until_stop_of_launch_id}
        )
      )
    end

    read_stops = fn ->
      Repo.all(
        from(s in "run_stops",
          where: s.run_id == type(^writer.run_id, :binary_id),
          order_by: s.launch_id,
          select: {s.launch_id, s.proof_sha256, s.accepted_at}
        )
      )
    end

    target = {Ecto.UUID.dump!(writer.run_id), fence_b["launch_id"]}
    assert read_target.() == target
    claim_b = WriterLock.fetch(ctx.instance.id, ctx.worktree_id)
    assert [{launch_a, _, _}] = a_stop = read_stops.()
    assert launch_a == fence_a["launch_id"]

    assert {:ok, %{replayed: true}} = release.(fence_a)

    assert {:ok, %{pausing: true}} =
             Driver.pause_take_over(ctx.task, user_credential(ctx.bob), %{
               expected_driver_revision: 2,
               expected_mode_generation: 2
             })

    assert {:error, :idempotency_conflict} =
             WriterLock.release!(
               ctx.worktree_id,
               credential,
               put_in(attrs.(fence_a), ["stop_proof", "os_mechanism"], "linux_process_group")
             )

    assert WriterLock.fetch(ctx.instance.id, ctx.worktree_id) == claim_b
    assert read_stops.() == a_stop
    assert read_target.() == target

    assert {:ok, %{replayed: false}} = release.(fence_b)
    stops = read_stops.()
    assert Enum.map(stops, &elem(&1, 0)) == [launch_a, fence_b["launch_id"]]
    assert {:ok, %{replayed: true}} = release.(fence_a)
    assert read_stops.() == stops
    assert read_target.() == target

    assert {:ok, %{pausing: false}} =
             Driver.pause_take_over(ctx.task, user_credential(ctx.bob), %{
               expected_driver_revision: 2,
               expected_mode_generation: 2
             })
  end

  defp create!(ctx, stage) do
    {:ok, intent, :created} =
      Gdd.create_intent(
        %{
          task_id: ctx.task,
          mode_generation: 1,
          stage: stage,
          subject_commit_oid: @subject,
          contract_rev: 1,
          check_policy_sha256: @policy,
          bundle_revision_id: ctx.bundle_id
        },
        Credential.instance(ctx.instance, ctx.alice)
      )

    intent
  end

  defp stage_run(ctx, kind, stage, access_mode, subject_oid) do
    fx =
      run(ctx.instance, ctx.alice, ctx.room, %{
        task_id: ctx.task,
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
      set: [subject_commit_oid: subject_oid, bundle_revision_id: Ecto.UUID.dump!(ctx.bundle_id)]
    )

    fx
  end
end
