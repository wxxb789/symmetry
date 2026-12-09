defmodule SymmetryControlWeb.RunTerminalTest do
  use SymmetryControl.AuthCase, async: false

  test "terminal settlement accepts within the grace window and replays idempotently", %{conn: conn} do
    {instance, _instance_token} = instance(user())
    run = run(instance)

    accepted = settle(conn, run, "terminal-one", %{"state" => "succeeded"})
    assert accepted.status == 200
    assert json_body(accepted)["outcome"] == "accepted"

    reordered = settle(conn, run, "terminal-one", %{"state" => "succeeded"}, reorder: true)
    assert reordered.status == 200
    assert json_body(reordered)["outcome"] == "replayed"

    conflict = settle(conn, run, "terminal-one", %{"state" => "failed"})
    assert conflict.status == 409
    assert json_body(conflict)["error"] == "idempotency_conflict"

    late = settle(conn, run, "terminal-two", %{"state" => "succeeded"})
    assert late.status == 409
    assert json_body(late)["error"] == "terminal_already_settled"
  end

  test "expired lease still allows terminal settlement inside eight minutes", %{conn: conn} do
    {instance, _instance_token} = instance(user())
    run = run(instance, %{expires_at: DateTime.shift(DateTime.utc_now(), minute: -5)})

    response = settle(conn, run, "terminal-grace", %{"state" => "succeeded"})
    assert response.status == 200
  end

  test "terminal settlement outside the grace window is rejected but exact replay survives", %{conn: conn} do
    {instance, _instance_token} = instance(user())

    accepted = run(instance)
    response = settle(conn, accepted, "terminal-persisted", %{"state" => "succeeded"})
    assert response.status == 200

    stale = run(instance, %{expires_at: DateTime.shift(DateTime.utc_now(), minute: -9)})
    late = settle(conn, stale, "terminal-stale", %{"state" => "succeeded"})
    assert late.status == 409
    assert json_body(late)["error"] == "terminal_grace_expired"

    replay = settle(conn, accepted, "terminal-persisted", %{"state" => "succeeded"})
    assert replay.status == 200
    assert json_body(replay)["outcome"] == "replayed"
  end

  test "exact replay stays idempotent after the grace window has fully elapsed", %{conn: conn} do
    {instance, _instance_token} = instance(user())
    run = run(instance)

    accepted = settle(conn, run, "terminal-late-replay", %{"state" => "succeeded"})
    assert accepted.status == 200

    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^run.run_id, :binary_id)),
      set: [expires_at: DateTime.shift(DateTime.utc_now(), minute: -20)]
    )

    replay = settle(conn, run, "terminal-late-replay", %{"state" => "succeeded"})
    assert replay.status == 200
    assert json_body(replay)["outcome"] == "replayed"
  end

  test "superseded fences lose ownership", %{conn: conn} do
    {instance, _instance_token} = instance(user())
    run = run(instance)

    response =
      conn
      |> send_bearer(run.run_token)
      |> json_put("/api/v2/runs/#{run.run_id}/terminal/terminal-superseded", %{
        "schema_version" => "symmetry.v2.terminal_transition",
        "generation" => 1,
        "claim_id" => Ecto.UUID.generate(),
        "transition_id" => "terminal-superseded",
        "state" => "succeeded"
      })

    assert response.status == 409
    assert json_body(response)["error"] == "ownership_lost"
  end

  test "a restarted daemon replays with its durable instance token", %{conn: conn} do
    {instance, instance_token} = instance(user())
    run = run(instance)

    accepted = settle(conn, run, "terminal-restart", %{"state" => "succeeded"})
    assert accepted.status == 200

    replay =
      conn
      |> send_bearer(instance_token)
      |> json_put(
        "/api/v2/runs/#{run.run_id}/terminal/terminal-restart",
        transition_body(run, "terminal-restart", %{"state" => "succeeded"})
      )

    assert replay.status == 200
    assert json_body(replay)["outcome"] == "replayed"
  end

  test "non-terminal progress fails closed on an expired lease", %{conn: conn} do
    {instance, _instance_token} = instance(user())
    live = run(instance)

    ok = progress(conn, live, 7)
    assert ok.status == 204

    stale = run(instance, %{expires_at: DateTime.shift(DateTime.utc_now(), minute: -1)})

    expired = progress(conn, stale, 9)
    assert expired.status == 409
    assert json_body(expired)["error"] == "lease_expired"
  end

  test "/api/v1 routes are retired with 410 protocol_retired", %{conn: conn} do
    for method <- [:get, :post, :put, :patch, :delete] do
      response = Phoenix.ConnTest.dispatch(conn, SymmetryControlWeb.Endpoint, method, "/api/v1/machines")
      assert response.status == 410
      assert json_body(response)["error"] == "protocol_retired"
    end
  end

  test "a superseded generation cannot settle as the current owner", %{conn: conn} do
    {instance, _instance_token} = instance(user())
    run = run(instance)

    Repo.update_all(
      from(e in "execution_requests", where: e.id == type(^request_id(run), :binary_id)),
      set: [current_generation: 2]
    )

    stale = settle(conn, run, "terminal-superseded-generation", %{"state" => "succeeded"})
    assert stale.status == 409
    assert json_body(stale)["error"] == "ownership_lost"

    assert Repo.one(from(r in "runs", where: r.id == type(^run.run_id, :binary_id), select: r.terminal_transition_id)) ==
             nil
  end

  test "progress is rejected on a settled run and on a superseded generation", %{conn: conn} do
    {instance, _instance_token} = instance(user())
    run = run(instance)

    assert progress(conn, run, 3).status == 204

    settled = settle(conn, run, "terminal-progress-guard", %{"state" => "succeeded"})
    assert settled.status == 200

    after_settle = progress(conn, run, 4)
    assert after_settle.status == 409
    assert json_body(after_settle)["error"] == "terminal_already_settled"

    {second_instance, _token} = instance(user())
    superseded = run(second_instance)
    request = request_id(superseded)

    Repo.update_all(
      from(e in "execution_requests", where: e.id == type(^request, :binary_id)),
      set: [current_generation: 2]
    )

    stale = progress(conn, superseded, 9)
    assert stale.status == 409
    assert json_body(stale)["error"] == "ownership_lost"
  end

  test "terminal transition identity must agree across path, body, and Idempotency-Key", %{conn: conn} do
    {instance, _instance_token} = instance(user())
    run = run(instance)

    body = transition_body(run, "terminal-other-identity", %{"state" => "succeeded"})

    mismatched_body =
      conn
      |> send_bearer(run.run_token)
      |> json_put("/api/v2/runs/#{run.run_id}/terminal/terminal-path-identity", body)

    assert mismatched_body.status == 400
    assert json_body(mismatched_body)["error"] == "transition_identity_mismatch"

    mismatched_header =
      conn
      |> send_bearer(run.run_token)
      |> put_req_header("idempotency-key", "terminal-header-identity")
      |> json_put("/api/v2/runs/#{run.run_id}/terminal/terminal-other-identity", body)

    assert mismatched_header.status == 400
    assert json_body(mismatched_header)["error"] == "transition_identity_mismatch"

    matching =
      conn
      |> send_bearer(run.run_token)
      |> put_req_header("idempotency-key", "terminal-other-identity")
      |> json_put("/api/v2/runs/#{run.run_id}/terminal/terminal-other-identity", body)

    assert matching.status == 200
  end

  test "duplicate or conflicting Idempotency-Key headers are rejected", %{conn: conn} do
    {instance, _instance_token} = instance(user())
    run = run(instance)
    body = transition_body(run, "terminal-dup-header", %{"state" => "succeeded"})

    conflicting_list =
      conn
      |> send_bearer(run.run_token)
      |> Map.update!(:req_headers, fn headers ->
        headers ++ [{"idempotency-key", "terminal-dup-header"}, {"idempotency-key", "terminal-other"}]
      end)
      |> json_put("/api/v2/runs/#{run.run_id}/terminal/terminal-dup-header", body)

    assert conflicting_list.status == 400
    assert json_body(conflicting_list)["error"] == "transition_identity_mismatch"

    combined_header =
      conn
      |> send_bearer(run.run_token)
      |> put_req_header("idempotency-key", "terminal-dup-header, terminal-other")
      |> json_put("/api/v2/runs/#{run.run_id}/terminal/terminal-dup-header", body)

    assert combined_header.status == 400
    assert json_body(combined_header)["error"] == "transition_identity_mismatch"
  end

  test "replaced lease claim rejects instance-token terminal settlement and changed runtime_epoch rejects progress", %{
    conn: conn
  } do
    {instance, instance_token} = instance(user())
    run = run(instance)

    # Replace the lease's claim_id (simulating a replacement lease on the same run/instance).
    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^run.run_id, :binary_id)),
      set: [claim_id: Ecto.UUID.dump!(Ecto.UUID.generate())]
    )

    stale_instance =
      conn
      |> send_bearer(instance_token)
      |> json_put(
        "/api/v2/runs/#{run.run_id}/terminal/terminal-replaced-claim",
        transition_body(run, "terminal-replaced-claim", %{"state" => "succeeded"})
      )

    assert stale_instance.status == 409
    assert json_body(stale_instance)["error"] == "ownership_lost"

    # Runtime epoch mismatch on progress is rejected even when lease is live and execution_request.epoch_id is 0.
    run2 = run(instance)

    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^run2.run_id, :binary_id)),
      set: [runtime_epoch: 3]
    )

    wrong_epoch =
      conn
      |> send_bearer(run2.run_token)
      |> json_post("/api/v2/runs/#{run2.run_id}/events", %{"observed_room_seq" => 1, "runtime_epoch" => 2})

    assert wrong_epoch.status == 409
    assert json_body(wrong_epoch)["error"] == "ownership_lost"

    omitted_epoch =
      conn
      |> send_bearer(run2.run_token)
      |> json_post("/api/v2/runs/#{run2.run_id}/events", %{"observed_room_seq" => 1})

    assert omitted_epoch.status == 400
    assert json_body(omitted_epoch)["error"] == "invalid_progress"

    matching_epoch =
      conn
      |> send_bearer(run2.run_token)
      |> json_post("/api/v2/runs/#{run2.run_id}/events", %{"observed_room_seq" => 1, "runtime_epoch" => 3})

    assert matching_epoch.status == 204

    # Instance-token new terminal settlement requires matching runtime_epoch.
    stale_terminal =
      conn
      |> send_bearer(instance_token)
      |> json_put(
        "/api/v2/runs/#{run2.run_id}/terminal/terminal-stale-epoch",
        transition_body(run2, "terminal-stale-epoch", %{"state" => "succeeded", "runtime_epoch" => 2})
      )

    assert stale_terminal.status == 409
    assert json_body(stale_terminal)["error"] == "ownership_lost"

    omitted_terminal =
      conn
      |> send_bearer(instance_token)
      |> json_put(
        "/api/v2/runs/#{run2.run_id}/terminal/terminal-no-epoch",
        Map.delete(transition_body(run2, "terminal-no-epoch", %{"state" => "succeeded"}), "runtime_epoch")
      )

    assert omitted_terminal.status == 409
    assert json_body(omitted_terminal)["error"] == "ownership_lost"
  end

  test "stop-proof and external-effect receipt endpoints are idempotent and contract-validated", %{conn: conn} do
    {instance_record, instance_token} = instance(user())
    live_run = run(instance_record)

    # Seed a worktree, task, handoff, and gdd_stage_intent for the instance's project/run.
    %{project_id: project_id} =
      Repo.one!(
        from(r in "runs",
          join: e in "execution_requests",
          on: e.id == r.execution_request_id,
          join: w in "workrooms",
          on: w.id == e.workroom_id,
          where: r.id == type(^live_run.run_id, :binary_id),
          select: %{project_id: w.project_id}
        )
      )

    repo_id =
      "repositories"
      |> Repo.insert_all(
        [%{project_id: project_id, provider: "github", full_name: "acme/repo", default_branch: "main"}],
        returning: [:id]
      )
      |> elem(1)
      |> hd()
      |> Map.fetch!(:id)

    worktree_id =
      "worktrees"
      |> Repo.insert_all(
        [
          %{
            instance_id: Ecto.UUID.dump!(instance_record.id),
            repository_id: repo_id,
            git_dir_fs_id: "git-#{System.unique_integer([:positive])}",
            toplevel_fs_id: "top-#{System.unique_integer([:positive])}",
            git_common_dir_fs_id: "common-#{System.unique_integer([:positive])}"
          }
        ],
        returning: [:id]
      )
      |> elem(1)
      |> hd()
      |> Map.fetch!(:id)

    task_id =
      "tasks"
      |> Repo.insert_all(
        [%{project_id: project_id, number: System.unique_integer([:positive]), title: "Task", execution_mode: "gdd"}],
        returning: [:id]
      )
      |> elem(1)
      |> hd()
      |> Map.fetch!(:id)

    switch_id = Ecto.UUID.generate()

    Repo.insert_all("agent_switch_handoffs", [
      %{
        task_id: task_id,
        worktree_id: worktree_id,
        switch_id: Ecto.UUID.dump!(switch_id),
        from_run_id: Ecto.UUID.dump!(live_run.run_id),
        state: "pending"
      }
    ])

    stop_body = %{
      "schema_version" => "symmetry.v2.switch_receipt",
      "switch_id" => switch_id,
      "worktree_id" => Ecto.UUID.load!(worktree_id),
      "from_run_id" => live_run.run_id,
      "stop_proof" => %{"wait_stopped" => true, "os_mechanism" => "windows_job_object"},
      "fidelity" => %{"converted" => true, "installed" => true, "loaded" => true, "losses" => []}
    }

    first_stop = conn |> send_bearer(instance_token) |> json_put("/api/v2/receipts/stop-proof/#{switch_id}", stop_body)
    assert first_stop.status == 200

    assert json_body(first_stop) == %{
             "kind" => "stop_proof",
             "id" => switch_id,
             "replayed" => false,
             "outcome" => "accepted"
           }

    replay_stop = conn |> send_bearer(instance_token) |> json_put("/api/v2/receipts/stop-proof/#{switch_id}", stop_body)
    assert replay_stop.status == 200

    assert json_body(replay_stop) == %{
             "kind" => "stop_proof",
             "id" => switch_id,
             "replayed" => true,
             "outcome" => "replayed"
           }

    action_key = "gdd:stage:publish:#{System.unique_integer([:positive])}"
    commit_oid = String.duplicate("a", 40)

    Repo.insert_all("gdd_stage_intents", [
      %{
        task_id: task_id,
        mode_generation: 1,
        stage: "publish",
        subject_commit_oid: commit_oid,
        contract_rev: 1,
        check_policy_sha256: :crypto.strong_rand_bytes(32),
        action_key: action_key,
        state: "pending"
      }
    ])

    effect_body = %{
      "schema_version" => "symmetry.v2.gdd_stage_receipt",
      "task_id" => Ecto.UUID.load!(task_id),
      "stage" => "publish",
      "subject_commit_oid" => commit_oid,
      "state" => "succeeded",
      "action_key" => action_key,
      "remote_receipt" => %{"pr" => 42}
    }

    first_effect = conn |> send_bearer(instance_token) |> json_put("/api/v2/receipts/effects/#{action_key}", effect_body)
    assert first_effect.status == 200

    assert json_body(first_effect) == %{
             "kind" => "external_effect",
             "id" => action_key,
             "replayed" => false,
             "outcome" => "accepted"
           }

    replay_effect = conn |> send_bearer(instance_token) |> json_put("/api/v2/receipts/effects/#{action_key}", effect_body)
    assert replay_effect.status == 200

    assert json_body(replay_effect) == %{
             "kind" => "external_effect",
             "id" => action_key,
             "replayed" => true,
             "outcome" => "replayed"
           }
  end

  defp request_id(run) do
    Repo.one!(
      from(r in "runs",
        where: r.id == type(^run.run_id, :binary_id),
        select: type(r.execution_request_id, :binary_id)
      )
    )
  end

  defp settle(conn, run, transition_id, overrides, opts \\ []) do
    body = transition_body(run, transition_id, overrides, opts)
    conn |> send_bearer(run.run_token) |> json_put("/api/v2/runs/#{run.run_id}/terminal/#{transition_id}", body)
  end

  defp transition_body(run, transition_id, overrides, opts \\ []) do
    body =
      Map.merge(
        %{
          "schema_version" => "symmetry.v2.terminal_transition",
          "generation" => 1,
          "claim_id" => run.claim_id,
          "transition_id" => transition_id,
          "state" => "succeeded",
          "runtime_epoch" => 0,
          "outcome" => %{"summary" => "done", "exit_code" => 0}
        },
        overrides
      )

    if opts[:reorder], do: body |> Enum.reverse() |> Map.new(), else: body
  end

  defp progress(conn, run, observed_room_seq) do
    conn
    |> send_bearer(run.run_token)
    |> json_post("/api/v2/runs/#{run.run_id}/events", %{"observed_room_seq" => observed_room_seq, "runtime_epoch" => 0})
  end
end
