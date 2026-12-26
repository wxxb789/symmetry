defmodule SymmetryControlWeb.CutoverDrainTest do
  use SymmetryControl.AuthCase, async: false

  import Ecto.Query
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Accounts
  alias SymmetryControl.Cutover
  alias SymmetryControl.Repo
  alias SymmetryControl.Settings
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Switches
  alias SymmetryControl.Worktrees
  alias SymmetryControl.Worktrees.WriterLock

  @local_id String.duplicate("a", 64)
  @proof %{"wait_stopped" => true, "os_mechanism" => "windows_job_object"}

  setup do
    :ok = SymmetryControl.CutoverTestSupport.reset_store!()
    :ok
  end

  defp operator_conn(user) do
    {_session, raw} = session_token(user)

    build_conn()
    |> send_cookie(Settings.session_cookie_name(), raw)
    |> send_csrf(raw)
  end

  defp fenced_proof(run) do
    Map.merge(@proof, %{
      "claim_id" => run.claim_id,
      "generation" => 1,
      "runtime_epoch" => 0,
      "owner_session_id" => "session-" <> run.run_id,
      "launch_id" => "launch-" <> run.run_id,
      "receipt_id" => "rcpt-" <> run.run_id
    })
  end

  defp table_count!(table) do
    %{rows: [[count]]} = Repo.query!("SELECT count(*) FROM #{table}")
    count
  end

  defp request(:get, conn, path, _body), do: Phoenix.ConnTest.get(conn, path)
  defp request(:post, conn, path, body), do: json_post(conn, path, body)

  defp enroll_body(access_token, fingerprint, kind \\ "member") do
    %{
      "schema_version" => "symmetry.v2.enroll_request",
      "access_token" => access_token,
      "instance_kind" => kind,
      "hostname" => "eng-ws",
      "os" => "windows",
      "arch" => "amd64",
      "machine_fingerprint" => fingerprint
    }
  end

  test "operator drain lifecycle is durable, idempotent, and fails closed when inactive" do
    operator = user()

    assert {:ok, %{"state" => "inactive", "drain_epoch" => 0, "drain_id" => nil}} =
             Cutover.drain_status(user_credential(operator))

    entered = json_post(operator_conn(operator), "/api/v2/cutover/drain", %{"reason" => "  legacy fleet cutover  "})
    assert entered.status == 200
    status = json_body(entered)
    assert status["state"] == "draining"
    assert status["drain_epoch"] == 1
    assert status["state_version"] == 1
    assert status["reason"] == "legacy fleet cutover"
    assert status["entered_by_user_id"] == operator.id
    assert is_binary(status["drain_id"])
    assert {:ok, _} = UUID.cast(status["drain_id"])
    assert String.ends_with?(status["entered_at"], "Z")
    assert String.ends_with?(status["updated_at"], "Z")
    assert is_nil(status["exited_at"])

    replay = json_post(operator_conn(operator), "/api/v2/cutover/drain", %{"reason" => "ignored"})
    assert replay.status == 200

    replay_status = json_body(replay)
    assert replay_status["drain_id"] == status["drain_id"]
    assert replay_status["drain_epoch"] == status["drain_epoch"]
    assert replay_status["state_version"] == status["state_version"]
    assert replay_status["reason"] == "legacy fleet cutover"

    shown = Phoenix.ConnTest.get(operator_conn(operator), "/api/v2/cutover/drain")
    assert shown.status == 200
    assert json_body(shown)["drain_id"] == status["drain_id"]

    exited = json_post(operator_conn(operator), "/api/v2/cutover/drain/exit", %{"drain_id" => status["drain_id"]})
    assert exited.status == 200
    exited_status = json_body(exited)
    assert exited_status["state"] == "inactive"
    assert exited_status["drain_epoch"] == 1
    assert exited_status["state_version"] == 2
    assert exited_status["drain_id"] == status["drain_id"]
    assert exited_status["exited_by_user_id"] == operator.id
    assert String.ends_with?(exited_status["exited_at"], "Z")

    inactive_exit = json_post(operator_conn(operator), "/api/v2/cutover/drain/exit", %{"drain_id" => status["drain_id"]})
    assert inactive_exit.status == 409
    assert json_body(inactive_exit)["error"] == "cutover_drain_inactive"

    inactive_inventory = Phoenix.ConnTest.get(operator_conn(operator), "/api/v2/cutover/inventory")
    assert inactive_inventory.status == 409
    assert json_body(inactive_inventory)["error"] == "cutover_drain_inactive"

    reentered = json_post(operator_conn(operator), "/api/v2/cutover/drain", %{"reason" => "second epoch"})
    assert reentered.status == 200
    reentered_status = json_body(reentered)
    assert reentered_status["state"] == "draining"
    assert reentered_status["drain_epoch"] == 2
    assert reentered_status["state_version"] == 3
    assert reentered_status["drain_id"] != status["drain_id"]
    assert {:ok, _} = UUID.cast(reentered_status["drain_id"])
  end

  test "operator cutover routes reject missing and non-operator credentials without mutating drain state" do
    operator = user()
    {instance, instance_token} = instance(operator)
    {_recall, recall_raw} = recall_token(operator, instance)
    run = run(instance)

    requests = [
      {:post, "/api/v2/cutover/drain", %{"reason" => "unauthorized"}},
      {:get, "/api/v2/cutover/drain", nil},
      {:get, "/api/v2/cutover/inventory", nil},
      {:post, "/api/v2/cutover/drain/exit", %{}}
    ]

    for {method, path, body} <- requests do
      missing = request(method, build_conn(), path, body)
      assert missing.status == 401
      assert json_body(missing)["error"] == "unauthenticated"

      for token <- [instance_token, run.run_token, recall_raw] do
        rejected = request(method, send_bearer(build_conn(), token), path, body)
        assert rejected.status == 403
        assert json_body(rejected)["error"] == "unauthorized_credential_class"
      end
    end

    assert {:ok, %{"state" => "inactive", "drain_epoch" => 0, "drain_id" => nil}} =
             Cutover.drain_status(user_credential(operator))
  end

  test "drain blocks HTTP and direct admission for writer and readonly requests with zero mutations" do
    alice = user()
    {instance, instance_token} = instance(alice)
    instance_cred = instance_credential(instance)
    project_id = project()
    worktree_id = worktree(instance, %{local_worktree_id: @local_id})
    task_id = task(project_id, alice, %{host_instance_id: instance.id, worktree_id: worktree_id})
    room = workroom(project_id, %{task_id: task_id, max_agent_hops: 3})

    writer_request =
      Admission.insert_request!(%{
        workroom_id: room,
        task_id: task_id,
        kind: "chat_turn",
        disposition: "wake",
        access_mode: "writer",
        target_agent_profile: "codex",
        cause_event_seq: 1,
        epoch_id: 0,
        state: "pending"
      })

    readonly_request =
      Admission.insert_request!(%{
        workroom_id: room,
        task_id: task_id,
        kind: "chat_turn",
        disposition: "wake",
        access_mode: "readonly",
        target_agent_profile: "codex",
        cause_event_seq: 2,
        epoch_id: 0,
        state: "pending"
      })

    assert {:ok, %{"drain_id" => drain_id}} = Cutover.enter_drain(user_credential(alice))

    for request_id <- [writer_request, readonly_request] do
      blocked =
        build_conn()
        |> send_bearer(instance_token)
        |> json_post("/api/v2/workrooms/#{room}/admit", %{"request_id" => request_id})

      assert blocked.status == 409
      assert json_body(blocked)["error"] == "cutover_drain_active"
      assert json_body(blocked)["retry"] == "after_refresh"
    end

    assert {:error, :cutover_drain_active} =
             Admission.admit_next(room, instance_cred, %{request_id: writer_request})

    assert {:error, :cutover_drain_active} =
             Admission.admit_next(room, instance_cred, %{request_id: readonly_request})

    assert table_count!("runs") == 0
    assert table_count!("leases") == 0
    assert table_count!("worktree_claims") == 0

    request_states =
      Repo.all(
        from(e in "execution_requests",
          where: e.workroom_id == type(^room, :binary_id),
          select: {e.id, e.state}
        )
      )

    assert Enum.all?(request_states, fn {_id, state} -> state == "pending" end)

    assert {:ok, _} = Cutover.exit_drain(user_credential(alice), %{"drain_id" => drain_id})

    assert {:ok, admitted} = Admission.admit_next(room, instance_cred, %{request_id: writer_request})
    assert admitted["access_mode"] == "writer"

    assert Repo.one!(
             from(c in "worktree_claims",
               where:
                 c.instance_id == type(^instance.id, :binary_id) and
                   c.worktree_id == type(^worktree_id, :binary_id),
               select: c.owner_run_id
             )
           ) == Ecto.UUID.dump!(admitted["run_id"])

    restored =
      build_conn()
      |> send_bearer(instance_token)
      |> json_post("/api/v2/workrooms/#{room}/admit", %{"request_id" => readonly_request})

    assert restored.status == 200
    assert json_body(restored)["access_mode"] == "readonly"
  end

  test "drain blocks HTTP and direct writer claims and switch initiation with zero mutations" do
    alice = user()
    {instance, instance_token} = instance(alice)
    instance_cred = instance_credential(instance)
    project_id = project()
    worktree_id = worktree(instance, %{local_worktree_id: @local_id})
    task_id = task(project_id, alice, %{host_instance_id: instance.id, worktree_id: worktree_id})
    room = workroom(project_id, %{task_id: task_id, max_agent_hops: 3})
    run = run(instance, alice, room, %{target_agent_profile: "codex", task_id: task_id})
    _claim_receipt = claim(instance, worktree_id, run)

    snapshot = fn ->
      Repo.one!(
        from(c in "worktree_claims",
          where:
            c.instance_id == type(^instance.id, :binary_id) and
              c.worktree_id == type(^worktree_id, :binary_id),
          select: %{
            owner_run_id: c.owner_run_id,
            active_switch_id: c.active_switch_id,
            fenced_until_stop_of_run_id: c.fenced_until_stop_of_run_id,
            lock_version: c.lock_version,
            owner_fence: c.owner_fence
          }
        )
      )
    end

    before_claim = snapshot.()
    assert {:ok, %{"drain_id" => drain_id}} = Cutover.enter_drain(user_credential(alice))

    claim_body = %{
      "schema_version" => "symmetry.v2.worktree_claim",
      "local_worktree_id" => @local_id,
      "owner_run_id" => run.run_id,
      "owner_session_id" => "session-" <> run.run_id,
      "access_mode" => "writer",
      "claim_id" => run.claim_id,
      "generation" => 1,
      "runtime_epoch" => 0,
      "launch_id" => "launch-" <> run.run_id,
      "receipt_id" => "rcpt-" <> run.run_id
    }

    blocked_claim =
      build_conn()
      |> send_bearer(instance_token)
      |> json_post("/api/v2/instances/#{instance.id}/worktree-claims", claim_body)

    assert blocked_claim.status == 409
    assert json_body(blocked_claim)["error"] == "cutover_drain_active"

    assert {:error, :cutover_drain_active} =
             WriterLock.acquire!(worktree_id, instance_cred, %{
               run_id: run.run_id,
               claim_id: run.claim_id,
               generation: 1,
               runtime_epoch: 0,
               owner_session_id: "session-" <> run.run_id,
               launch_id: "launch-" <> run.run_id,
               receipt_id: "rcpt-" <> run.run_id
             })

    switch_body = %{
      "from_run_id" => run.run_id,
      "to_agent_profile" => "claude_code",
      "expected_driver_revision" => 1
    }

    blocked_switch =
      json_post(operator_conn(alice), "/api/v2/tasks/#{task_id}/switch", switch_body)

    assert blocked_switch.status == 409
    assert json_body(blocked_switch)["error"] == "cutover_drain_active"

    assert {:error, :cutover_drain_active} =
             Switches.initiate(task_id, user_credential(alice), %{
               from_run_id: run.run_id,
               to_agent_profile: "claude_code",
               expected_driver_revision: 1
             })

    assert snapshot.() == before_claim
    assert table_count!("agent_switch_handoffs") == 0
    assert table_count!("run_commands") == 0

    assert {:ok, _} = Cutover.exit_drain(user_credential(alice), %{"drain_id" => drain_id})

    restored_claim =
      build_conn()
      |> send_bearer(instance_token)
      |> json_post("/api/v2/instances/#{instance.id}/worktree-claims", claim_body)

    assert restored_claim.status == 200
    assert json_body(restored_claim)["state"] == "writer"

    restored_switch = json_post(operator_conn(alice), "/api/v2/tasks/#{task_id}/switch", switch_body)
    assert restored_switch.status == 202
    switch_id = json_body(restored_switch)["switch_id"]
    assert is_binary(switch_id)

    assert Repo.one!(
             from(c in "worktree_claims",
               where:
                 c.instance_id == type(^instance.id, :binary_id) and
                   c.worktree_id == type(^worktree_id, :binary_id),
               select: c.active_switch_id
             )
           ) == Ecto.UUID.dump!(switch_id)
  end

  test "drain blocks enrollment and re-enrollment without consuming proofs, and exit restores them" do
    oid = Ecto.UUID.generate()
    alice = user(%{"oid" => oid})
    fingerprint = "machine:revoked-#{Ecto.UUID.generate()}"
    {revoked, _revoked_token} = instance(alice, %{machine_fingerprint: fingerprint})
    assert :ok = Accounts.revoke_instance(revoked.id, alice.id)
    revoked_before = Repo.get!(Accounts.Instance, revoked.id)

    fresh_fingerprint = "machine:fresh-#{Ecto.UUID.generate()}"
    enroll_proof = enrollment_token(%{"oid" => oid})
    re_enroll_proof = enrollment_token(%{"oid" => oid})

    counts_before = {
      table_count!("instances"),
      table_count!("users"),
      table_count!("enrollment_receipts")
    }

    assert {:ok, %{"drain_id" => drain_id}} = Cutover.enter_drain(user_credential(alice))

    blocked_enroll =
      json_post(
        build_conn(),
        "/api/v2/instances/enroll",
        enroll_body(enroll_proof, fresh_fingerprint)
      )

    assert blocked_enroll.status == 409
    assert json_body(blocked_enroll)["error"] == "cutover_drain_active"

    blocked_re_enroll =
      json_post(
        build_conn(),
        "/api/v2/instances/#{revoked.id}/re-enroll",
        enroll_body(re_enroll_proof, fingerprint)
      )

    assert blocked_re_enroll.status == 409
    assert json_body(blocked_re_enroll)["error"] == "cutover_drain_active"

    attrs = %{
      instance_kind: "member",
      hostname: "eng-ws",
      os: "windows",
      arch: "amd64"
    }

    assert {:error, :cutover_drain_active} =
             Accounts.enroll_instance(enroll_proof, Map.put(attrs, :machine_fingerprint, fresh_fingerprint))

    assert {:error, :cutover_drain_active} =
             Accounts.re_enroll_instance(revoked.id, re_enroll_proof, Map.put(attrs, :machine_fingerprint, fingerprint))

    assert {
             table_count!("instances"),
             table_count!("users"),
             table_count!("enrollment_receipts")
           } == counts_before

    revoked_after = Repo.get!(Accounts.Instance, revoked.id)
    assert revoked_after.revoked_at
    assert revoked_after.token_sha256 == revoked_before.token_sha256

    assert {:ok, _} = Cutover.exit_drain(user_credential(alice), %{"drain_id" => drain_id})

    assert {:ok, %{outcome: :issued, instance: issued}} =
             Accounts.enroll_instance(enroll_proof, Map.put(attrs, :machine_fingerprint, fresh_fingerprint))

    assert issued.machine_fingerprint == fresh_fingerprint
    assert issued.id != revoked.id

    restored_re_enroll =
      json_post(
        build_conn(),
        "/api/v2/instances/#{revoked.id}/re-enroll",
        enroll_body(re_enroll_proof, fingerprint)
      )

    assert restored_re_enroll.status == 201
    assert json_body(restored_re_enroll)["instance_id"] == revoked.id
    re_enrolled = Repo.get!(Accounts.Instance, revoked.id)
    assert is_nil(re_enrolled.revoked_at)
    assert re_enrolled.token_sha256 != revoked_before.token_sha256
  end

  test "release succeeds during drain in the canonical authenticated release envelope format and clears pausing barriers" do
    alice = user()
    {instance, instance_token} = instance(alice)
    project_id = project()
    worktree_id = worktree(instance, %{local_worktree_id: @local_id})
    task_id = task(project_id, alice, %{host_instance_id: instance.id, worktree_id: worktree_id})
    room = workroom(project_id, %{task_id: task_id, max_agent_hops: 3})
    run = run(instance, alice, room, %{target_agent_profile: "codex", task_id: task_id})
    _claim_receipt = claim(instance, worktree_id, run)

    Repo.update_all(
      from(t in "tasks", where: t.id == type(^task_id, :binary_id)),
      set: [
        pausing_until_stop_of_run_id: Ecto.UUID.dump!(run.run_id),
        pausing_until_stop_of_launch_id: "launch-" <> run.run_id
      ]
    )

    assert {:ok, _} = Cutover.enter_drain(user_credential(alice))

    stop_proof = %{
      "wait_stopped" => true,
      "os_mechanism" => "windows_job_object",
      "launch_id" => "launch-" <> run.run_id,
      "receipt_id" => "rcpt-" <> run.run_id
    }

    release_body = %{
      "schema_version" => "symmetry.v2.worktree_release",
      "local_worktree_id" => @local_id,
      "owner_run_id" => run.run_id,
      "owner_session_id" => "session-" <> run.run_id,
      "claim_id" => run.claim_id,
      "generation" => 1,
      "runtime_epoch" => 0,
      "launch_id" => "launch-" <> run.run_id,
      "stop_proof" => stop_proof
    }

    released =
      build_conn()
      |> send_bearer(instance_token)
      |> json_post("/api/v2/instances/#{instance.id}/worktree-claims/release", release_body)

    assert released.status == 200
    assert json_body(released)["state"] == "unclaimed"

    stored =
      Repo.one!(
        from(c in "worktree_claims",
          where:
            c.instance_id == type(^instance.id, :binary_id) and
              c.worktree_id == type(^worktree_id, :binary_id),
          select: %{
            owner_run_id: c.owner_run_id,
            active_switch_id: c.active_switch_id,
            fenced_until_stop_of_run_id: c.fenced_until_stop_of_run_id
          }
        )
      )

    assert stored.owner_run_id == nil
    assert stored.active_switch_id == nil
    assert stored.fenced_until_stop_of_run_id == nil

    assert Repo.one!(
             from(s in "run_stops",
               where: s.run_id == type(^run.run_id, :binary_id),
               select: {s.fence, s.stop_proof}
             )
           ) == {
             %{
               "claim_id" => run.claim_id,
               "generation" => 1,
               "runtime_epoch" => 0,
               "owner_session_id" => "session-" <> run.run_id,
               "launch_id" => "launch-" <> run.run_id,
               "receipt_id" => "rcpt-" <> run.run_id
             },
             stop_proof
           }

    refute SymmetryControl.Worktrees.RunStops.pause_blocked?(SymmetryControl.Tasks.lock!(task_id))
  end

  test "stop-proof and switch-completion settle authenticated in-flight switches during drain" do
    alice = user()
    {instance, instance_token} = instance(alice)
    project_id = project()
    worktree_id = worktree(instance, %{local_worktree_id: @local_id})
    task_id = task(project_id, alice, %{host_instance_id: instance.id, worktree_id: worktree_id})
    room = workroom(project_id, %{task_id: task_id, max_agent_hops: 3})
    run = run(instance, alice, room, %{target_agent_profile: "codex", task_id: task_id})
    _claim_receipt = claim(instance, worktree_id, run)

    assert {:ok, initiated} =
             Switches.initiate(task_id, user_credential(alice), %{
               from_run_id: run.run_id,
               to_agent_profile: "claude_code",
               expected_driver_revision: 1
             })

    switch_id = initiated.switch_id
    assert {:ok, _} = Cutover.enter_drain(user_credential(alice))

    proof = fenced_proof(run)

    stop_body = %{
      "schema_version" => "symmetry.v2.switch_receipt",
      "switch_id" => switch_id,
      "worktree_id" => worktree_id,
      "from_run_id" => run.run_id,
      "stop_proof" => proof,
      "fidelity" => %{"converted" => true, "installed" => false, "loaded" => false, "losses" => []}
    }

    stop =
      build_conn()
      |> send_bearer(instance_token)
      |> json_put("/api/v2/receipts/stop-proof/#{switch_id}", stop_body)

    assert stop.status == 200
    assert json_body(stop)["outcome"] == "accepted"

    assert Repo.one!(
             from(h in "agent_switch_handoffs", where: h.switch_id == type(^switch_id, :binary_id), select: h.state)
           ) == "stop_proven"

    completion = %{
      "schema_version" => "symmetry.v2.switch_completion",
      "switch_id" => switch_id,
      "worktree_id" => worktree_id,
      "from_run_id" => run.run_id,
      "outcome" => "completed",
      "stop_proof" => proof,
      "fidelity" => %{
        "converted" => true,
        "installed" => true,
        "loaded" => true,
        "resumed" => nil,
        "seeded_target_session_id" => "target-session-cutover",
        "losses" => %{
          "encrypted_thinking_stripped" => 0,
          "role_flattened" => 0,
          "aborted_partial_tool" => 0,
          "truncated_tool_output" => 0,
          "fallback_constructed_context" => 0
        }
      }
    }

    completed =
      build_conn()
      |> send_bearer(instance_token)
      |> json_put("/api/v2/receipts/switch-completion/#{switch_id}", completion)

    assert completed.status == 200
    completed_body = json_body(completed)
    assert completed_body["state"] == "completed"
    refute completed_body["replayed"]

    claim_row =
      Repo.one!(
        from(c in "worktree_claims",
          where:
            c.instance_id == type(^instance.id, :binary_id) and
              c.worktree_id == type(^worktree_id, :binary_id),
          select: %{owner_run_id: c.owner_run_id, active_switch_id: c.active_switch_id}
        )
      )

    assert claim_row.owner_run_id == nil
    assert claim_row.active_switch_id == nil

    assert {:ok, %{"state" => "draining"}} = Cutover.drain_status(user_credential(alice))
  end

  test "terminal settlement and external-effect receipts succeed during drain" do
    terminal_user = user()
    {terminal_instance, _terminal_token} = instance(terminal_user)
    terminal_run = run(terminal_instance)

    effect_user = user()
    {effect_instance, effect_token} = instance(effect_user)
    project_id = project()
    bundle_id = bundle_revision()
    bundle_bin = Ecto.UUID.dump!(bundle_id)
    policy_sha256 = :binary.copy(<<5>>, 32)
    commit_oid = String.duplicate("a", 40)
    effect_task = task(project_id, effect_user, %{execution_mode: "gdd"})

    Repo.update_all(
      from(t in "tasks", where: t.id == type(^effect_task, :binary_id)),
      set: [check_policy_sha256: policy_sha256, active_bundle_revision_id: bundle_bin]
    )

    effect_run =
      run(effect_instance, %{
        task_id: Ecto.UUID.dump!(effect_task),
        kind: "external_effect",
        stage: "publish",
        disposition: "stage",
        subject_commit_oid: commit_oid,
        bundle_revision_id: bundle_bin
      })

    action_key = "gdd:stage:publish:cutover:#{System.unique_integer([:positive])}"

    Repo.insert_all("gdd_stage_intents", [
      %{
        task_id: Ecto.UUID.dump!(effect_task),
        mode_generation: 1,
        stage: "publish",
        subject_commit_oid: commit_oid,
        contract_rev: 1,
        check_policy_sha256: policy_sha256,
        bundle_revision_id: bundle_bin,
        admitted_instance_id: Ecto.UUID.dump!(effect_instance.id),
        admitted_run_id: Ecto.UUID.dump!(effect_run.run_id),
        action_key: action_key,
        state: "dispatch_admitted"
      }
    ])

    operator = user()
    assert {:ok, _} = Cutover.enter_drain(user_credential(operator))

    terminal_body = %{
      "schema_version" => "symmetry.v2.terminal_transition",
      "generation" => 1,
      "claim_id" => terminal_run.claim_id,
      "transition_id" => "cutover-terminal",
      "state" => "succeeded",
      "runtime_epoch" => 0,
      "outcome" => %{"summary" => "done", "exit_code" => 0}
    }

    terminal =
      build_conn()
      |> send_bearer(terminal_run.run_token)
      |> json_put("/api/v2/runs/#{terminal_run.run_id}/terminal/cutover-terminal", terminal_body)

    assert terminal.status == 200
    assert json_body(terminal)["outcome"] == "accepted"

    effect_body = %{
      "schema_version" => "symmetry.v2.gdd_stage_receipt",
      "task_id" => effect_task,
      "stage" => "publish",
      "subject_commit_oid" => commit_oid,
      "state" => "succeeded",
      "action_key" => action_key,
      "remote_receipt" => %{
        "provider" => "github",
        "outcome" => "created",
        "pr_number" => 42,
        "head_oid" => commit_oid,
        "verified_head_oid" => true
      }
    }

    effect =
      build_conn()
      |> send_bearer(effect_token)
      |> json_put("/api/v2/receipts/effects/#{action_key}", effect_body)

    assert effect.status == 200
    assert json_body(effect)["outcome"] == "accepted"
  end

  test "a revoked instance remains rejected on release while drain is active" do
    alice = user()
    {instance, instance_token} = instance(alice)
    project_id = project()
    worktree_id = worktree(instance, %{local_worktree_id: @local_id})
    task_id = task(project_id, alice, %{host_instance_id: instance.id, worktree_id: worktree_id})
    room = workroom(project_id, %{task_id: task_id, max_agent_hops: 3})
    run = run(instance, alice, room, %{target_agent_profile: "codex", task_id: task_id})
    _claim_receipt = claim(instance, worktree_id, run)

    assert {:ok, _} = Cutover.enter_drain(user_credential(alice))
    assert :ok = Accounts.revoke_instance(instance.id, alice.id)

    release_body = %{
      "schema_version" => "symmetry.v2.worktree_release",
      "local_worktree_id" => @local_id,
      "owner_run_id" => run.run_id,
      "owner_session_id" => "session-" <> run.run_id,
      "claim_id" => run.claim_id,
      "generation" => 1,
      "runtime_epoch" => 0,
      "launch_id" => "launch-" <> run.run_id,
      "stop_proof" => %{
        "wait_stopped" => true,
        "os_mechanism" => "windows_job_object",
        "launch_id" => "launch-" <> run.run_id,
        "receipt_id" => "rcpt-" <> run.run_id
      }
    }

    rejected =
      build_conn()
      |> send_bearer(instance_token)
      |> json_post("/api/v2/instances/#{instance.id}/worktree-claims/release", release_body)

    assert rejected.status == 401
    assert json_body(rejected)["error"] == "credential_revoked"

    assert {:error, :credential_revoked} =
             WriterLock.release!(worktree_id, instance_credential(instance), %{
               run_id: run.run_id,
               claim_id: run.claim_id,
               generation: 1,
               runtime_epoch: 0,
               owner_session_id: "session-" <> run.run_id,
               launch_id: "launch-" <> run.run_id,
               stop_proof: release_body["stop_proof"]
             })

    # 0048c revocation forfeits the Run and releases its matching claim; the
    # revoked credential is still rejected before any release mutation.
    assert Repo.one!(
             from(c in "worktree_claims",
               where:
                 c.instance_id == type(^instance.id, :binary_id) and
                   c.worktree_id == type(^worktree_id, :binary_id),
               select: c.owner_run_id
             )
           ) == nil
  end

  test "Worktrees.claim preserves :cutover_drain_state_missing when the drain row is absent" do
    alice = user()
    {instance, _instance_token} = instance(alice)
    project_id = project()
    worktree_id = worktree(instance, %{local_worktree_id: @local_id})
    task_id = task(project_id, alice, %{host_instance_id: instance.id, worktree_id: worktree_id})
    room = workroom(project_id, %{task_id: task_id, max_agent_hops: 3})
    run = run(instance, alice, room, %{target_agent_profile: "codex", task_id: task_id})

    Repo.query!("DELETE FROM cutover_drain_state WHERE id = 1")

    claim_attrs = %{
      "local_worktree_id" => @local_id,
      "owner_run_id" => run.run_id,
      "owner_session_id" => "session-" <> run.run_id,
      "claim_id" => run.claim_id,
      "generation" => 1,
      "runtime_epoch" => 0,
      "launch_id" => "launch-" <> run.run_id
    }

    assert {:error, :cutover_drain_state_missing} =
             Worktrees.claim(claim_attrs, instance_credential(instance))

    assert Repo.aggregate(
             from(c in "worktree_claims", where: c.instance_id == type(^instance.id, :binary_id)),
             :count
           ) == 0
  end

  test "Worktrees.release preserves :credential_revoked for a revoked credential" do
    alice = user()
    {instance, _instance_token} = instance(alice)
    project_id = project()
    worktree_id = worktree(instance, %{local_worktree_id: @local_id})
    task_id = task(project_id, alice, %{host_instance_id: instance.id, worktree_id: worktree_id})
    room = workroom(project_id, %{task_id: task_id, max_agent_hops: 3})
    run = run(instance, alice, room, %{target_agent_profile: "codex", task_id: task_id})
    _claim_receipt = claim(instance, worktree_id, run)
    assert :ok = Accounts.revoke_instance(instance.id, alice.id)

    release_attrs = %{
      "local_worktree_id" => @local_id,
      "owner_run_id" => run.run_id,
      "owner_session_id" => "session-" <> run.run_id,
      "claim_id" => run.claim_id,
      "generation" => 1,
      "runtime_epoch" => 0,
      "launch_id" => "launch-" <> run.run_id,
      "stop_proof" => fenced_proof(run)
    }

    assert {:error, :credential_revoked} =
             Worktrees.release(release_attrs, instance_credential(instance))

    assert Repo.one!(
             from(c in "worktree_claims",
               where:
                 c.instance_id == type(^instance.id, :binary_id) and
                   c.worktree_id == type(^worktree_id, :binary_id),
               select: c.owner_run_id
             )
           ) == nil
  end
end
