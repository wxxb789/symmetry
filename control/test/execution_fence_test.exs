defmodule SymmetryControl.ExecutionFenceTest do
  use SymmetryControl.DataCase, async: false

  alias SymmetryControl.Accounts
  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.AuthFixtures
  alias SymmetryControl.Execution.Fence
  alias SymmetryControl.Repo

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
end
