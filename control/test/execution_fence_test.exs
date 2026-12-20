defmodule SymmetryControl.ExecutionFenceTest do
  use SymmetryControl.DataCase, async: false

  alias SymmetryControl.Accounts
  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.AuthFixtures
  alias SymmetryControl.Execution.Fence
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

  defp stream_opts(run), do: [fence: %{claim_id: run.claim_id, generation: 1, runtime_epoch: 0}]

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

    body = %{
      "schema_version" => "symmetry.v2.terminal_transition",
      "generation" => 1,
      "claim_id" => run.claim_id,
      "transition_id" => "post-reenroll-stale",
      "runtime_epoch" => 0,
      "state" => "succeeded"
    }

    assert {:error, :credential_revoked} =
             Runs.settle_terminal(run.run_id, "post-reenroll-stale", body, stale_cred)

    assert {:error, :credential_revoked} =
             Fence.verify_stream!(run.run_id, stale_cred, stream_opts(run))

    {:ok, fresh_cred} = Accounts.authenticate_instance(new_raw_token)

    assert {:ok, {:accepted, _receipt}} =
             Runs.settle_terminal(run.run_id, "post-reenroll-fresh", Map.put(body, "transition_id", "post-reenroll-fresh"), fresh_cred)
  end

  test "Admission.admit_next/3 rejects a revoked instance at the domain seam with :credential_revoked" do
    user = AuthFixtures.user()
    {instance, raw_token} = AuthFixtures.instance(user)
    {:ok, cred} = Accounts.authenticate_instance(raw_token)
    workroom_id = SymmetryControl.GraphFixtures.workroom(SymmetryControl.GraphFixtures.project())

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
             Admission.admit_next(workroom_id, cred, %{request_id: request_id})
  end

  test "authorized live progress persists advisory_progress_seq and post-restart unsettled terminal requires matching epoch" do
    user = AuthFixtures.user()
    {instance, raw_token} = AuthFixtures.instance(user)
    {:ok, inst_cred} = Accounts.authenticate_instance(raw_token)
    workroom_id = SymmetryControl.GraphFixtures.workroom(SymmetryControl.GraphFixtures.project())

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

    {:ok, admitted} = Admission.admit_next(workroom_id, inst_cred, %{request_id: request_id})

    run_cred = %Credential{
      kind: :run_token,
      id: admitted["run_id"],
      instance_id: instance.id,
      user_id: user.id,
      raw_token: admitted["run_token"]
    }

    assert :ok =
             Runs.record_progress(
               admitted["run_id"],
               %{claim_id: admitted["claim_id"], generation: 1, runtime_epoch: 0, observed_room_seq: 3},
               run_cred
             )

    assert 3 ==
             Repo.one!(
               from(r in "runs",
                 where: r.id == type(^admitted["run_id"], :binary_id),
                 select: r.advisory_progress_seq
               )
             )

    # Simulate restart rotating ephemeral lease_token while preserving settled/unsettled epoch fencing:
    # run_token is rejected with :unauthorized, stale epoch is rejected with :ownership_lost,
    # and durable instance_token with the current epoch settles and replays idempotently.
    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^admitted["run_id"], :binary_id)),
      set: [runtime_epoch: 1, lease_token_sha256: Token.hash("post-restart-invalidated")]
    )

    body = %{
      "schema_version" => "symmetry.v2.terminal_transition",
      "generation" => 1,
      "claim_id" => admitted["claim_id"],
      "transition_id" => "post-restart-t1",
      "runtime_epoch" => 0,
      "state" => "succeeded"
    }

    assert {:error, :unauthorized} = Runs.settle_terminal(admitted["run_id"], "post-restart-t1", body, run_cred)
    assert {:error, :ownership_lost} = Runs.settle_terminal(admitted["run_id"], "post-restart-t1", body, inst_cred)
    current_body = Map.put(body, "runtime_epoch", 1)
    assert {:ok, {:accepted, _}} = Runs.settle_terminal(admitted["run_id"], "post-restart-t1", current_body, inst_cred)
    assert {:ok, {:replayed, _}} = Runs.settle_terminal(admitted["run_id"], "post-restart-t1", current_body, inst_cred)
  end
end
