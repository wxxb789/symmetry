defmodule SymmetryControlWeb.EnrollmentTest do
  use SymmetryControl.AuthCase, async: false

  import SymmetryControl.GraphFixtures, only: [project: 0, task: 3, workroom: 2, worktree: 1, run: 4]

  alias Ecto.Adapters.SQL.Sandbox
  alias Phoenix.Socket.Broadcast
  alias SymmetryControl.Accounts.EnrollmentReceipt
  alias SymmetryControl.Accounts.Instance
  alias SymmetryControl.Accounts.User
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs
  alias SymmetryControl.Settings
  alias SymmetryControl.Workrooms.Notify

  test "delegated v2 API access token enrolls a member instance", %{conn: conn} do
    response = enroll(conn, enrollment_token())

    assert response.status == 201
    body = json_body(response)
    assert body["schema_version"] == "symmetry.v2.enroll_response"
    assert body["instance_token"] =~ ~r/^sym_inst_/
    assert {:ok, _expiry, _offset} = DateTime.from_iso8601(body["token_expires_at"])
  end

  test "a malformed enrollment body is rejected before any identity work", %{conn: conn} do
    duplicate =
      raw_post(
        conn,
        "/api/v2/instances/enroll",
        ~s({"schema_version":"symmetry.v2.enroll_request","schema_version":"symmetry.v2.enroll_request"})
      )

    assert duplicate.status == 400
    assert json_body(duplicate)["context"]["class"] == "duplicate_key"
  end

  test "browser ID tokens, Graph tokens, expired tokens, and app-only tokens are rejected", %{conn: conn} do
    browser = enroll(conn, id_token())
    assert browser.status == 401
    assert json_body(browser)["error"] == "invalid_enrollment_token_class"

    graph = enroll(conn, sign(enrollment_claims(%{"aud" => "https://graph.microsoft.com"})))
    assert graph.status == 401
    assert json_body(graph)["error"] == "invalid_enrollment_token_class"

    expired = enroll(conn, enrollment_token(%{"exp" => System.system_time(:second) - 600}))
    assert expired.status == 401
    assert json_body(expired)["context"]["code"] == "token_expired"

    app_only = enroll(conn, enrollment_token(%{"idtyp" => "app"}))
    assert app_only.status == 401
    assert json_body(app_only)["error"] == "invalid_enrollment_token_class"

    list_scopes = enroll(conn, enrollment_token(%{"scp" => ["Instance.Enroll"]}))
    assert list_scopes.status == 401
    assert json_body(list_scopes)["error"] == "invalid_enrollment_token_class"

    wrong_party = enroll(conn, enrollment_token(%{"azp" => "22222222-2222-2222-2222-222222222222"}))
    assert wrong_party.status == 401
    assert json_body(wrong_party)["context"]["code"] == "authorized_party_mismatch"

    missing_subject = enroll(conn, enrollment_token(%{"sub" => ""}))
    assert missing_subject.status == 401
    assert json_body(missing_subject)["context"]["code"] == "missing_subject"
  end

  test "the same enrollment proof replays the original credential instead of rotating it", %{conn: conn} do
    token = enrollment_token()
    fingerprint = "machine:#{Ecto.UUID.generate()}"

    first = enroll(conn, token, fingerprint)
    assert first.status == 201
    %{"instance_id" => instance_id, "instance_token" => instance_token} = json_body(first)

    replay = enroll(conn, token, fingerprint)
    assert replay.status == 200
    assert json_body(replay)["instance_id"] == instance_id
    assert json_body(replay)["instance_token"] == instance_token

    assert Repo.aggregate(from(i in Instance, where: i.machine_fingerprint == ^fingerprint), :count) == 1
  end

  test "instance credential rotation invalidates previews only for rooms with active runs" do
    oid = Ecto.UUID.generate()
    alice = user(%{"oid" => oid})
    fingerprint = "machine:preview-scope-#{Ecto.UUID.generate()}"
    {instance_record, _token} = instance(alice, %{machine_fingerprint: fingerprint})

    project_id = project()
    wt = worktree(instance_record)
    task_id = task(project_id, alice, %{host_instance_id: instance_record.id, worktree_id: wt})
    active_task_id = task(project_id, alice, %{host_instance_id: instance_record.id, worktree_id: wt})
    terminal_room = workroom(project_id, %{task_id: task_id})
    active_room = workroom(project_id, %{task_id: active_task_id})

    terminal_run = run(instance_record, alice, terminal_room, %{task_id: task_id})
    _active_run = run(instance_record, alice, active_room, %{task_id: active_task_id})

    Repo.update_all(
      from(r in "runs", where: r.id == type(^terminal_run.run_id, :binary_id)),
      set: [state: "succeeded"]
    )

    terminal_topic = "workroom:events:" <> terminal_room
    active_topic = "workroom:events:" <> active_room
    :ok = Notify.subscribe(terminal_room)
    :ok = Notify.subscribe(active_room)

    proof = enrollment_token(%{"oid" => oid})

    assert {:ok, %{outcome: :issued, instance: %{id: instance_id}}} =
             SymmetryControl.Accounts.enroll_instance(proof, %{
               instance_kind: "member",
               hostname: "eng-ws",
               os: "windows",
               arch: "amd64",
               machine_fingerprint: fingerprint
             })

    assert instance_id == instance_record.id
    assert_receive %Broadcast{event: "preview_invalidate", topic: ^active_topic}, 1_000
    refute_receive %Broadcast{event: "preview_invalidate", topic: ^terminal_topic}, 150
  end

  test "a revoked instance is never resurrected by enrollment and requires explicit re-enrollment", %{conn: conn} do
    oid = Ecto.UUID.generate()
    token = enrollment_token(%{"oid" => oid})
    fingerprint = "machine:#{Ecto.UUID.generate()}"
    first = enroll(conn, token, fingerprint)
    %{"instance_id" => instance_id} = json_body(first)

    instance = Repo.get!(Instance, instance_id)
    assert :ok = SymmetryControl.Accounts.revoke_instance(instance_id, instance.owner_user_id)

    rejected = enroll(conn, enrollment_token(%{"oid" => oid}), fingerprint)
    assert rejected.status == 409
    assert json_body(rejected)["error"] == "instance_revoked"
    assert DateTime.before?(Repo.get!(Instance, instance_id).revoked_at, DateTime.utc_now())

    re_enrolled =
      json_post(
        conn,
        "/api/v2/instances/#{instance_id}/re-enroll",
        enroll_body(enrollment_token(%{"oid" => oid}), fingerprint)
      )

    assert re_enrolled.status == 201
    assert json_body(re_enrolled)["instance_id"] == instance_id
    assert is_nil(Repo.get!(Instance, instance_id).revoked_at)
  end

  test "re-enrollment durably revokes prior child recall tokens and run tokens instead of reviving them", %{conn: conn} do
    oid = Ecto.UUID.generate()
    fingerprint = "machine:#{Ecto.UUID.generate()}"
    first = enroll(conn, enrollment_token(%{"oid" => oid}), fingerprint)
    assert first.status == 201
    %{"instance_id" => instance_id} = json_body(first)

    user = Repo.get_by!(User, entra_oid: oid)
    instance_record = Repo.get!(Instance, instance_id)
    {_recall, raw_recall} = recall_token(user, instance_record)
    live_run = run(instance_record)
    {:ok, prior_run_credential} = SymmetryControl.Accounts.authenticate_run(live_run.run_id, live_run.run_token)
    progress = %{claim_id: live_run.claim_id, generation: 1, runtime_epoch: 0, observed_room_seq: 1}
    assert {:ok, _receipt} = Runs.record_progress(live_run.run_id, progress, prior_run_credential)

    assert mcp(conn, raw_recall).status == 200
    assert :ok = SymmetryControl.Accounts.revoke_instance(instance_id, user.id)

    re_enrolled =
      json_post(
        conn,
        "/api/v2/instances/#{instance_id}/re-enroll",
        enroll_body(enrollment_token(%{"oid" => oid}), fingerprint)
      )

    assert re_enrolled.status == 201

    # Old child recall token stays revoked even though parent instance is active again.
    revoked_mcp = mcp(conn, raw_recall)
    assert revoked_mcp.status == 401
    assert json_body(revoked_mcp)["error"] == "credential_revoked"

    # Old run token cannot be revived either.
    assert {:error, :credential_invalid} = SymmetryControl.Accounts.authenticate_run(live_run.run_id, live_run.run_token)

    assert {:error, :unauthorized} =
             Runs.record_progress(live_run.run_id, %{progress | observed_room_seq: 2}, prior_run_credential)
  end

  test "re-enrollment never extends an already-expired run lease's terminal grace window", %{conn: conn} do
    oid = Ecto.UUID.generate()
    fingerprint = "machine:#{Ecto.UUID.generate()}"
    first = enroll(conn, enrollment_token(%{"oid" => oid}), fingerprint)
    assert first.status == 201
    %{"instance_id" => instance_id} = json_body(first)

    user = Repo.get_by!(User, entra_oid: oid)
    instance_record = Repo.get!(Instance, instance_id)
    forfeited_run = run(instance_record, %{expires_at: DateTime.shift(DateTime.utc_now(), hour: -2)})

    assert :ok = SymmetryControl.Accounts.revoke_instance(instance_id, user.id)

    re_enrolled =
      json_post(
        conn,
        "/api/v2/instances/#{instance_id}/re-enroll",
        enroll_body(enrollment_token(%{"oid" => oid}), fingerprint)
      )

    assert re_enrolled.status == 201
    %{"instance_token" => new_instance_token} = json_body(re_enrolled)

    # 0048c revocation forfeits the pre-reenroll Run without reopening it.
    late_forfeited =
      conn
      |> send_bearer(new_instance_token)
      |> json_put("/api/v2/runs/#{forfeited_run.run_id}/terminal/terminal-reopened-grace", %{
        "schema_version" => "symmetry.v2.terminal_transition",
        "generation" => 1,
        "claim_id" => forfeited_run.claim_id,
        "transition_id" => "terminal-reopened-grace",
        "state" => "succeeded",
        "runtime_epoch" => 0
      })

    assert late_forfeited.status == 409
    assert json_body(late_forfeited)["error"] == "terminal_already_settled"

    long_expired_run = run(instance_record, %{expires_at: DateTime.shift(DateTime.utc_now(), hour: -2)})

    # Attempting a new terminal settlement with the new instance token MUST fail with terminal_grace_expired.
    late =
      conn
      |> send_bearer(new_instance_token)
      |> json_put("/api/v2/runs/#{long_expired_run.run_id}/terminal/terminal-reopened-grace", %{
        "schema_version" => "symmetry.v2.terminal_transition",
        "generation" => 1,
        "claim_id" => long_expired_run.claim_id,
        "transition_id" => "terminal-reopened-grace",
        "state" => "succeeded",
        "runtime_epoch" => 0
      })

    assert late.status == 409
    assert json_body(late)["error"] == "terminal_grace_expired"
  end

  test "enrollment proof digest is retained through exp + clock skew and never returns a superseded bearer", %{conn: conn} do
    oid = Ecto.UUID.generate()
    fingerprint = "machine:#{Ecto.UUID.generate()}"
    # Proof 1 expires 10 seconds ago, still admissible under 60s clock skew.
    proof_1 = enrollment_token(%{"oid" => oid, "exp" => System.system_time(:second) - 10})
    first = enroll(conn, proof_1, fingerprint)
    assert first.status == 201
    %{"instance_token" => token_1} = json_body(first)

    # Proof 2 enrolls a different fingerprint, triggering cleanup of expired receipts.
    other = enroll(conn, enrollment_token(%{"oid" => oid}), "machine:#{Ecto.UUID.generate()}")
    assert other.status == 201

    # Proof 1 is still retained inside its skew window and replays its original token instead of minting a new one.
    replay_1 = enroll(conn, proof_1, fingerprint)
    assert replay_1.status == 200
    assert json_body(replay_1)["instance_token"] == token_1

    # Proof 3 rotates the instance's credential on the same fingerprint.
    rotated = enroll(conn, enrollment_token(%{"oid" => oid}), fingerprint)
    assert rotated.status == 201
    %{"instance_token" => token_2} = json_body(rotated)
    assert token_2 != token_1

    # Replaying proof 1 must NOT return the superseded token_1.
    superseded = enroll(conn, proof_1, fingerprint)
    assert superseded.status == 409
    assert json_body(superseded)["error"] == "enrollment_proof_superseded"
  end

  test "re-enrollment rejects a live instance and a changed trust class", %{conn: conn} do
    oid = Ecto.UUID.generate()
    fingerprint = "machine:#{Ecto.UUID.generate()}"
    first = enroll(conn, enrollment_token(%{"oid" => oid}), fingerprint)
    %{"instance_id" => instance_id} = json_body(first)

    live =
      json_post(
        conn,
        "/api/v2/instances/#{instance_id}/re-enroll",
        enroll_body(enrollment_token(%{"oid" => oid}), fingerprint)
      )

    assert live.status == 409
    assert json_body(live)["error"] == "instance_not_revoked"

    changed = enroll(conn, enrollment_token(%{"oid" => oid}), fingerprint, "automation")
    assert changed.status == 409
    assert json_body(changed)["error"] == "instance_kind_conflict"
  end

  test "enrollment proofs are rate limited per enrolled user", %{conn: conn} do
    previous = Application.get_env(:symmetry_control, :entra)

    Application.put_env(
      :symmetry_control,
      :entra,
      Keyword.put(previous, :enrollment_rate_limit_per_hour, 1)
    )

    on_exit(fn -> Application.put_env(:symmetry_control, :entra, previous) end)

    user_oid = Ecto.UUID.generate()

    first = enroll(conn, enrollment_token(%{"oid" => user_oid}))
    assert first.status == 201

    second = enroll(conn, enrollment_token(%{"oid" => user_oid}))
    assert second.status == 429
    assert json_body(second)["error"] == "enrollment_rate_limited"
  end

  test "revoking an instance immediately rejects HTTP and MCP requests", %{conn: conn} do
    oid = Ecto.UUID.generate()
    enrollment = enroll(conn, enrollment_token(%{"oid" => oid}))
    assert enrollment.status == 201
    %{"instance_id" => instance_id, "instance_token" => instance_token} = json_body(enrollment)

    user = Repo.get_by!(User, entra_oid: oid)
    {_session, raw_session} = session_token(user)
    {_recall, raw_recall} = recall_token(user, Repo.get!(Instance, instance_id))

    assert mcp(conn, raw_recall).status == 200

    revoke =
      conn
      |> send_cookie(Settings.session_cookie_name(), raw_session)
      |> send_csrf(raw_session)
      |> post("/api/v2/instances/#{instance_id}/revoke")

    assert revoke.status == 204

    http = conn |> send_bearer(instance_token) |> json_post("/api/v2/recall-tokens", %{})
    assert http.status == 401
    assert json_body(http)["error"] == "credential_revoked"

    mcp_response = mcp(conn, raw_recall)
    assert mcp_response.status == 401
    assert json_body(mcp_response)["error"] == "credential_revoked"
  end

  test "automation instances cannot mint recall tokens", %{conn: conn} do
    enrollment = enroll(conn, enrollment_token(), "machine:#{Ecto.UUID.generate()}", "automation")
    assert enrollment.status == 201
    %{"instance_token" => instance_token} = json_body(enrollment)

    response =
      conn
      |> send_bearer(instance_token)
      |> json_post("/api/v2/recall-tokens", %{"schema_version" => "symmetry.v2.recall_token_request"})

    assert response.status == 403
    assert json_body(response)["error"] == "unauthorized_credential_class"
  end

  test "disabling a user rejects derived recall tokens", %{conn: conn} do
    oid = Ecto.UUID.generate()
    enrollment = enroll(conn, enrollment_token(%{"oid" => oid}))
    %{"instance_token" => instance_token, "instance_id" => instance_id} = json_body(enrollment)

    user = Repo.get_by!(User, entra_oid: oid)
    {_recall, raw_recall} = recall_token(user, Repo.get!(Instance, instance_id))

    assert mcp(conn, raw_recall).status == 200

    Repo.update_all(from(u in User, where: u.id == ^user.id), set: [disabled_at: DateTime.utc_now()])

    response = mcp(conn, raw_recall)
    assert response.status == 403
    assert json_body(response)["error"] == "user_disabled"

    rejected = conn |> send_bearer(instance_token) |> json_post("/api/v2/recall-tokens", %{})
    assert rejected.status == 403
    assert json_body(rejected)["error"] == "user_disabled"
  end

  test "enrollment rolls back if proof expires while blocked on an instance FOR UPDATE lock" do
    # Use an unshared sandbox checkout so two concurrent transactions contend on the real PG row lock.
    Sandbox.mode(Repo, :auto)
    on_exit(fn -> Sandbox.mode(Repo, :manual) end)

    oid = Ecto.UUID.generate()
    fingerprint = "machine:lock-deadline-#{Ecto.UUID.generate()}"
    user = user(%{"oid" => oid})
    {existing, original_token} = instance(user, %{machine_fingerprint: fingerprint})
    original_sha = existing.token_sha256

    on_exit(fn ->
      Repo.delete_all(from(r in EnrollmentReceipt, where: r.instance_id == ^existing.id))
      Repo.delete_all(from(i in Instance, where: i.id == ^existing.id))
      Repo.delete_all(from(u in User, where: u.id == ^user.id))
    end)

    # Pin a proof whose acceptance deadline (exp + skew) is 1 second in the future.
    skew = Settings.clock_skew_seconds()
    exp = System.system_time(:second) - skew + 1
    proof = enrollment_token(%{"oid" => oid, "exp" => exp})
    parent = self()

    locker =
      Task.async(fn ->
        Repo.transaction(fn ->
          _ = Repo.one!(from(i in Instance, where: i.id == ^existing.id, lock: "FOR UPDATE"))
          send(parent, :lock_acquired)
          receive do: (:release_lock -> :ok)
        end)
      end)

    assert_receive :lock_acquired, 2_000

    enroller =
      Task.async(fn ->
        SymmetryControl.Accounts.enroll_instance(proof, %{
          instance_kind: "member",
          hostname: "eng-ws",
          os: "windows",
          arch: "amd64",
          machine_fingerprint: fingerprint
        })
      end)

    # Let the enrollment enter the transaction, pass the pre-lock check, and block on `FOR UPDATE`
    # until after `exp + skew` has elapsed, then release the row lock.
    Process.sleep(1_500)
    send(locker.pid, :release_lock)
    assert {:ok, :ok} = Task.await(locker, 5_000)
    assert {:error, {:entra, :token_expired}} = Task.await(enroller, 5_000)

    # The original credential and receipt table must be untouched (full rollback).
    reloaded = Repo.get!(Instance, existing.id)
    assert reloaded.token_sha256 == original_sha
    assert {:ok, _} = SymmetryControl.Accounts.authenticate_instance(original_token)

    assert Repo.aggregate(
             from(r in EnrollmentReceipt, where: r.instance_id == ^existing.id),
             :count
           ) == 0
  end

  defp enroll(conn, access_token, fingerprint \\ nil, kind \\ "member") do
    json_post(
      conn,
      "/api/v2/instances/enroll",
      enroll_body(access_token, fingerprint || "machine:#{Ecto.UUID.generate()}", kind)
    )
  end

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

  defp mcp(conn, token) do
    conn
    |> send_bearer(token)
    |> json_post("/mcp/symmetry", %{"jsonrpc" => "2.0", "id" => 1, "method" => "tools/list"})
  end
end
