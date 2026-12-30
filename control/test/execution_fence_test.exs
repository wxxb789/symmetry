defmodule SymmetryControl.ExecutionFenceTest do
  use SymmetryControl.DataCase, async: false

  alias SymmetryControl.Accounts
  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.AuthFixtures
  alias SymmetryControl.Clock
  alias SymmetryControl.Execution.Fence
  alias SymmetryControl.GraphFixtures
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs
  alias SymmetryControl.Workrooms.Admission

  defp instance_credential(user, instance) do
    %Credential{kind: :instance_token, id: instance.id, instance_id: instance.id, user_id: user.id}
  end

  defp run_credential(user, run) do
    %Credential{
      kind: :run_token,
      id: run.run_id,
      instance_id: run.instance.id,
      user_id: user.id,
      raw_token: run.run_token
    }
  end

  defp stream_opts(run), do: [fence: %{claim_id: run.claim_id}]

  defp run_row(run_id) do
    row = Repo.one!(from(r in "runs", where: r.id == type(^run_id, :binary_id), select: map(r, [:id, :instance_id])))
    %{id: Ecto.UUID.load!(row.id), instance_id: Ecto.UUID.load!(row.instance_id)}
  end

  test "lock_and_authorize_instance!/2 rejects a revoked instance with :credential_revoked" do
    user = AuthFixtures.user()
    {instance, _token} = AuthFixtures.instance(user)
    run = AuthFixtures.run(instance)

    assert {:ok, %Fence{}} =
             Repo.transaction(fn -> Fence.lock_and_authorize_instance!(run.run_id, instance.id) end)

    assert :ok = Accounts.revoke_instance(instance.id, user.id)

    assert {:error, :credential_revoked} =
             Repo.transaction(fn -> Fence.lock_and_authorize_instance!(run.run_id, instance.id) end)
  end

  test "verify_stream!/3 rejects a revoked instance with :credential_revoked" do
    user = AuthFixtures.user()
    {instance, _token} = AuthFixtures.instance(user)
    run = AuthFixtures.run(instance)
    credential = instance_credential(user, instance)

    assert {:ok, %{run: %{id: run_id}, lease_expires_at: %DateTime{}}} =
             Fence.verify_stream!(run.run_id, credential, stream_opts(run))

    assert run_id == run.run_id
    assert :ok = Accounts.revoke_instance(instance.id, user.id)
    assert {:error, :credential_revoked} = Fence.verify_stream!(run.run_id, credential, stream_opts(run))
  end

  test "an unrevoked unrelated instance gets :unauthorized for a revoked run across all fence entry points" do
    user = AuthFixtures.user()
    {owner, _owner_token} = AuthFixtures.instance(user)
    {caller, _caller_token} = AuthFixtures.instance(user)
    run = AuthFixtures.run(owner)
    row = run_row(run.run_id)
    credential = instance_credential(user, caller)
    assert :ok = Accounts.revoke_instance(owner.id, user.id)

    assert {:error, :unauthorized} =
             Repo.transaction(fn -> Fence.authorize_owner!(row, credential) end)

    assert {:error, :unauthorized} =
             Repo.transaction(fn -> Fence.lock_and_authorize_instance!(run.run_id, caller.id) end)

    assert {:error, :unauthorized} = Fence.verify_stream!(run.run_id, credential, stream_opts(run))
  end

  test "a revoked instance gets :credential_revoked across all fence entry points for own and other runs" do
    user = AuthFixtures.user()
    {revoked, _revoked_token} = AuthFixtures.instance(user)
    {other, _other_token} = AuthFixtures.instance(user)
    own_run = AuthFixtures.run(revoked)
    other_run = AuthFixtures.run(other)
    own_row = run_row(own_run.run_id)
    other_row = run_row(other_run.run_id)
    instance_token = instance_credential(user, revoked)
    run_token = run_credential(user, own_run)
    foreign_run_token = %{run_token | id: other_run.run_id}
    assert :ok = Accounts.revoke_instance(revoked.id, user.id)

    for {fixture, row, credential} <- [
          {own_run, own_row, instance_token},
          {other_run, other_row, instance_token},
          {own_run, own_row, run_token},
          {other_run, other_row, foreign_run_token}
        ] do
      assert {:error, :credential_revoked} =
               Repo.transaction(fn -> Fence.authorize_owner!(row, credential) end)

      assert {:error, :credential_revoked} =
               Repo.transaction(fn -> Fence.lock_and_authorize_instance!(fixture.run_id, revoked.id) end)

      assert {:error, :credential_revoked} =
               Fence.verify_stream!(fixture.run_id, credential, stream_opts(fixture))
    end
  end

  test "an instance credential authenticated before revocation is rejected after re-enrollment rotates the token" do
    user = AuthFixtures.user()
    {instance, raw_token} = AuthFixtures.instance(user)
    run = AuthFixtures.run(instance)
    {:ok, stale_cred} = Accounts.authenticate_instance(raw_token)

    assert :ok = Accounts.revoke_instance(instance.id, user.id)

    # Simulate explicit re-enrollment clearing revoked_at and rotating token_sha256 on the same instance row.
    new_raw_token = Token.random("sym_inst_", 32)

    Repo.update_all(
      from(i in "instances", where: i.id == type(^instance.id, :binary_id)),
      set: [revoked_at: nil, token_sha256: Token.hash(new_raw_token)]
    )

    # Revocation forfeits the pre-reenroll Run; the rotated token must authorize a new Run.
    fresh_run = AuthFixtures.run(instance)

    body = %{
      "schema_version" => "symmetry.v2.terminal_transition",
      "claim_id" => fresh_run.claim_id,
      "transition_id" => "post-reenroll-stale",
      "state" => "succeeded"
    }

    assert {:error, :credential_revoked} =
             Runs.settle_terminal(run.run_id, "post-reenroll-stale", body, stale_cred)

    assert {:error, :credential_revoked} =
             Runs.settle_terminal(fresh_run.run_id, "post-reenroll-stale", body, stale_cred)

    assert {:error, :credential_revoked} =
             Fence.verify_stream!(fresh_run.run_id, stale_cred, stream_opts(fresh_run))

    {:ok, fresh_cred} = Accounts.authenticate_instance(new_raw_token)

    assert {:ok, {:accepted, _receipt}} =
             Runs.settle_terminal(
               fresh_run.run_id,
               "post-reenroll-fresh",
               Map.put(body, "transition_id", "post-reenroll-fresh"),
               fresh_cred
             )
  end

  test "Admission.admit_next/3 rejects a revoked instance at the domain seam with :credential_revoked" do
    user = AuthFixtures.user()
    {instance, raw_token} = AuthFixtures.instance(user)
    {:ok, cred} = Accounts.authenticate_instance(raw_token)
    workroom_id = GraphFixtures.workroom(GraphFixtures.project())

    request_id =
      Admission.insert_request!(%{
        workroom_id: workroom_id,
        task_id: nil,
        root_request_id: nil,
        kind: "chat_turn",
        stage: nil,
        disposition: "wake",
        access_mode: "readonly",
        target_agent_profile: "codex",
        cause_event_seq: System.unique_integer([:positive]),
        epoch_id: 0,
        reconcile_attempt: 0,
        seed_payload: nil,
        state: "pending"
      })

    assert :ok = Accounts.revoke_instance(instance.id, user.id)

    assert {:error, :credential_revoked} =
             Admission.admit_next(workroom_id, cred, %{request_id: request_id, claim_id: Ecto.UUID.generate()})
  end

  test "the admitted writer fence is live at expiry, not a microsecond later, without lease re-admission" do
    user = AuthFixtures.user()
    {instance, instance_token} = AuthFixtures.instance(user)
    {:ok, inst_cred} = Accounts.authenticate_instance(instance_token)
    project = GraphFixtures.project()
    local_worktree_id = String.duplicate("a", 64)
    worktree = GraphFixtures.worktree(instance, %{local_worktree_id: local_worktree_id})
    task = GraphFixtures.task(project, user, %{host_instance_id: instance.id, worktree_id: worktree})
    workroom_id = GraphFixtures.workroom(project, %{task_id: task})

    request_id =
      Admission.insert_request!(%{
        workroom_id: workroom_id,
        task_id: task,
        root_request_id: nil,
        kind: "chat_turn",
        stage: nil,
        disposition: "wake",
        access_mode: "writer",
        target_agent_profile: "codex",
        cause_event_seq: System.unique_integer([:positive]),
        epoch_id: 0,
        reconcile_attempt: 0,
        seed_payload: nil,
        state: "pending"
      })

    admit_attrs = %{request_id: request_id, claim_id: Ecto.UUID.generate(), local_worktree_id: local_worktree_id}
    assert {:ok, admitted} = Admission.admit_next(workroom_id, inst_cred, admit_attrs)
    run_id = admitted["run_id"]
    {:ok, run_cred} = Accounts.authenticate_run(run_id, admitted["run_token"])
    {:ok, expiry, 0} = DateTime.from_iso8601(admitted["lease_expires_at"])
    identity = Map.take(admitted, ~w(claim_id))
    progress = Map.put(identity, :observed_room_seq, 3)
    stream = [workroom_id: workroom_id, fence: identity]

    Clock.put_test_time(expiry)
    assert Accounts.live_run_credential?(run_cred)
    assert {:ok, _} = Fence.verify_stream!(run_id, run_cred, stream)

    assert {:ok, %{"run_id" => ^run_id, "run_token" => replay_token}} =
             Admission.admit_next(workroom_id, inst_cred, admit_attrs)

    assert replay_token != admitted["run_token"]
    assert {:ok, run_cred} = Accounts.authenticate_run(run_id, replay_token)
    assert {:ok, %{"lease_expires_at" => renewed_expiry}} = Runs.record_progress(run_id, progress, run_cred)
    {:ok, parsed_renewed, 0} = DateTime.from_iso8601(renewed_expiry)
    assert DateTime.compare(parsed_renewed, DateTime.shift(expiry, minute: 10)) == :eq

    expiry |> DateTime.shift(minute: 10) |> DateTime.add(1, :microsecond) |> Clock.put_test_time()
    refute Accounts.live_run_credential?(run_cred)
    assert {:error, :lease_expired} = Fence.verify_stream!(run_id, run_cred, stream)
    assert {:error, :lease_expired} = Admission.admit_next(workroom_id, inst_cred, admit_attrs)
    assert {:error, :lease_expired} = Runs.record_progress(run_id, %{progress | observed_room_seq: 4}, run_cred)

    assert {:error, :no_runnable_request} =
             Admission.admit_next(workroom_id, inst_cred, %{admit_attrs | claim_id: Ecto.UUID.generate()})

    assert 3 ==
             Repo.one!(
               from(r in "runs",
                 where: r.id == type(^run_id, :binary_id),
                 select: r.advisory_progress_seq
               )
             )

    # Recovery uses the durable instance credential and the unchanged admitted identity.
    body =
      Map.merge(identity, %{
        "schema_version" => "symmetry.v2.terminal_transition",
        "transition_id" => "recovered-terminal",
        "state" => "succeeded"
      })

    assert {:ok, {:accepted, _}} = Runs.settle_terminal(run_id, "recovered-terminal", body, inst_cred)
    Clock.put_test_time(DateTime.shift(expiry, second: 481))
    assert {:ok, {:replayed, _}} = Runs.settle_terminal(run_id, "recovered-terminal", body, inst_cred)
  end
end
